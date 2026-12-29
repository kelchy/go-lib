package mongo

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kelchy/go-lib/common"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver"
)

type observerContextKey struct{}

type observedSpan struct {
	name   string
	attrs  []common.Attr
	errors []error
	ends   int
	status common.SpanStatus
}

func (s *observedSpan) SetAttributes(attrs ...common.Attr) { s.attrs = append(s.attrs, attrs...) }
func (s *observedSpan) RecordError(err error)              { s.errors = append(s.errors, err) }
func (s *observedSpan) End()                               { s.ends++ }
func (s *observedSpan) SetStatus(status common.SpanStatus) { s.status = status }

type observedHistogram struct {
	name  string
	value float64
	attrs []common.Attr
	span  any
}

type recordingObserver struct {
	mu         sync.Mutex
	spans      []*observedSpan
	parents    []any
	histograms []observedHistogram
}

func (o *recordingObserver) Start(ctx context.Context, name string, attrs ...common.Attr) (context.Context, common.Span) {
	s := &observedSpan{name: name, attrs: attrs}
	o.mu.Lock()
	o.spans = append(o.spans, s)
	o.parents = append(o.parents, ctx.Value(observerContextKey{}))
	o.mu.Unlock()
	return context.WithValue(ctx, observerContextKey{}, s), s
}

func (o *recordingObserver) Histogram(ctx context.Context, name string, value float64, attrs ...common.Attr) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.histograms = append(o.histograms, observedHistogram{name, value, attrs, ctx.Value(observerContextKey{})})
}

func attribute(attrs []common.Attr, key string) any {
	for i := len(attrs) - 1; i >= 0; i-- {
		if attrs[i].Key == key {
			return attrs[i].Value
		}
	}
	return nil
}

func checkObserved(t *testing.T, o *recordingObserver, index int, command, result, errorType string) {
	t.Helper()
	s := o.spans[index]
	h := o.histograms[index]
	if s.name != "mongo."+command || s.ends != 1 || h.name != "mongo.command.duration" || h.span != s {
		t.Fatalf("span/histogram = %+v / %+v", s, h)
	}
	for _, attrs := range [][]common.Attr{s.attrs, h.attrs} {
		if attribute(attrs, "mongo.command") != command || attribute(attrs, "mongo.result") != result {
			t.Fatalf("wrong command/result: %+v", attrs)
		}
		if got := attribute(attrs, "error.type"); (errorType == "" && got != nil) || (errorType != "" && got != errorType) {
			t.Fatalf("error.type = %v, want %q", got, errorType)
		}
	}
	wantStatus := common.SpanStatusSuccess
	if errorType != "" {
		wantStatus = common.SpanStatusFailure
	}
	if s.status != wantStatus || len(s.errors) != 0 || attribute(h.attrs, "mongo.database") != nil {
		t.Fatalf("status/errors/metric database = %+v / %+v", s, h)
	}
}

func TestObserverOptions(t *testing.T) {
	var typedNil *recordingObserver
	for _, opts := range [][]Option{nil, {nil}, {WithObserver(nil)}, {WithObserver(typedNil)}} {
		if observerOptions(opts...).Monitor != nil {
			t.Fatal("nil observer installed a monitor")
		}
	}
	if observerOptions(WithObserver(common.NoopObserver{})).Monitor == nil {
		t.Fatal("value observer did not install monitor")
	}
	if _, err := NewWithOptions(context.Background(), "mongodb://localhost"); err == nil {
		t.Fatal("NewWithOptions must require a database")
	}
	if _, err := NewWithOptions(context.Background(), "invalid", WithObserver(&recordingObserver{})); err == nil {
		t.Fatal("invalid URI accepted")
	}
}

func TestObserverMockOutcomesAndPrivacy(t *testing.T) {
	const secret = "distinctive-document-and-error-secret-245"
	concern := bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}, {Key: "writeConcernError", Value: bson.D{
		{Key: "code", Value: int32(100)}, {Key: "errmsg", Value: secret}, {Key: "keyValue", Value: secret}, {Key: "keyPattern", Value: secret},
	}}}
	duplicate := bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 0}, {Key: "writeErrors", Value: bson.A{
		bson.D{{Key: "index", Value: 0}, {Key: "code", Value: int32(11000)}, {Key: "errmsg", Value: secret}, {Key: "keyValue", Value: secret}, {Key: "keyPattern", Value: secret}},
	}}}
	failure := bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: int32(11000)}, {Key: "errmsg", Value: secret}}
	o := &recordingObserver{}
	opts := observerOptions(WithObserver(o))
	mockDeployment(opts, bson.D{{Key: "ok", Value: 1}}, emptyCursor, duplicate, concern, failure)
	// Authentication is not performed by the mock deployment. The password must
	// still never reach telemetry through construction or URI application.
	uri := "mongodb://username:distinctive-password-secret-245@localhost/test"
	ctx := context.WithValue(context.Background(), observerContextKey{}, "parent")
	c, err := newClientWithOptions(ctx, uri, true, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(context.Background()) }()
	if _, err := c.Find(ctx, "items", bson.M{"filter": secret}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.InsertOne(ctx, "items", bson.M{"value": secret}); !IsDuplicateKeyError(err) {
		t.Fatalf("insert = %v", err)
	}
	if _, err := c.InsertOne(ctx, "items", bson.M{"value": secret}); err == nil {
		t.Fatal("write concern error missing")
	}
	_, err = c.ClaimOne(ctx, "items", map[string]any{"filter": secret}, map[string]any{"$set": map[string]any{"value": secret}}, ClaimOptions{})
	if !IsDuplicateKeyError(err) {
		t.Fatalf("findAndModify = %v", err)
	}
	for i, tc := range []struct{ command, result, code string }{
		{"ping", "ok", ""}, {"find", "ok", ""}, {"insert", "write", "11000"}, {"insert", "write", "100"}, {"findAndModify", "command", "11000"},
	} {
		checkObserved(t, o, i, tc.command, tc.result, tc.code)
		if o.parents[i] != "parent" || attribute(o.spans[i].attrs, "mongo.database") == nil || attribute(o.spans[i].attrs, common.SpanKindAttr) != "client" {
			t.Fatalf("parent/start attrs incorrect: %+v", o.spans[i])
		}
	}
	assertPrivate(t, o, secret, "distinctive-password-secret-245", uri)
}

func assertPrivate(t *testing.T, o *recordingObserver, secrets ...string) {
	t.Helper()
	var text strings.Builder
	for _, s := range o.spans {
		fmt.Fprintf(&text, "%s%+v", s.name, s.attrs)
		for _, err := range s.errors {
			for err != nil {
				fmt.Fprint(&text, err)
				err = errors.Unwrap(err)
			}
		}
	}
	for _, h := range o.histograms {
		fmt.Fprintf(&text, "%s%+v", h.name, h.attrs)
	}
	for _, secret := range secrets {
		if strings.Contains(text.String(), secret) {
			t.Fatalf("telemetry leaked %q", secret)
		}
	}
}

func TestObserverPreservesWriteResults(t *testing.T) {
	concern := bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}, {Key: "writeConcernError", Value: bson.D{
		{Key: "code", Value: int32(100)}, {Key: "errmsg", Value: "concern-message"},
	}}}
	for _, reply := range []bson.D{duplicateKey, concern} {
		var results []*mongo.InsertOneResult
		var callErrors []error
		var wrappedResults []any
		var wrappedErrors []error
		for _, obs := range []common.Observer{nil, &recordingObserver{}} {
			opts := observerOptions(WithObserver(obs))
			mockDeployment(opts, bson.D{{Key: "ok", Value: 1}}, reply, reply)
			c, err := newClientWithOptions(context.Background(), "mongodb://localhost/test", true, opts)
			if err != nil {
				t.Fatal(err)
			}
			result, err := c.Db.Collection("items").InsertOne(context.Background(), bson.D{{Key: "_id", Value: 1}})
			results = append(results, result)
			callErrors = append(callErrors, err)
			wrappedResult, wrappedError := c.InsertOne(context.Background(), "items", bson.D{{Key: "_id", Value: 1}})
			wrappedResults = append(wrappedResults, wrappedResult)
			wrappedErrors = append(wrappedErrors, wrappedError)
			_ = c.Close(context.Background())
		}
		if !reflect.DeepEqual(wrappedResults[0], wrappedResults[1]) || !reflect.DeepEqual(wrappedErrors[0], wrappedErrors[1]) {
			t.Fatal("observer changed wrapper result or error")
		}
		if !reflect.DeepEqual(results[0], results[1]) || !reflect.DeepEqual(callErrors[0], callErrors[1]) || callErrors[0] == nil {
			t.Fatalf("observer changed result or error: %#v / %#v, %#v / %#v", results[0], results[1], callErrors[0], callErrors[1])
		}
	}
}

func TestObserverFailureKinds(t *testing.T) {
	for _, tc := range []struct {
		err          error
		result, code string
	}{
		{context.Canceled, "canceled", "canceled"},
		{fmt.Errorf("sensitive: %w", context.DeadlineExceeded), "timeout", "timeout"},
		{driver.Error{Labels: []string{driver.NetworkError}, Message: "sensitive"}, "network", "network"},
		{driver.Error{Code: 123, Message: "sensitive"}, "command", "123"},
		{errors.New("sensitive"), "command", "command"},
	} {
		o := &recordingObserver{}
		m := newCommandMonitor(o)
		m.Started(context.Background(), &event.CommandStartedEvent{CommandName: "find", DatabaseName: "test", RequestID: 1})
		e := event.CommandFinishedEvent{RequestID: 1, Duration: 125 * time.Millisecond}
		m.Failed(context.Background(), &event.CommandFailedEvent{CommandFinishedEvent: e, Failure: tc.err})
		m.Failed(context.Background(), &event.CommandFailedEvent{CommandFinishedEvent: e, Failure: tc.err})
		checkObserved(t, o, 0, "find", tc.result, tc.code)
		if len(m.pending) != 0 || len(o.histograms) != 1 || o.histograms[0].value != 0.125 {
			t.Fatalf("unfinished/duplicate/incorrect duration: %+v", o.histograms)
		}
		assertPrivate(t, o, "sensitive")
	}
}

func TestObserverConcurrentMatching(t *testing.T) {
	o := &recordingObserver{}
	m := newCommandMonitor(o)
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			connection := fmt.Sprint(i)
			// Reuse the request ID on distinct connections, like an int32 wrap.
			m.Started(context.Background(), &event.CommandStartedEvent{CommandName: "ping", ConnectionID: connection, RequestID: 7})
			e := event.CommandFinishedEvent{ConnectionID: connection, RequestID: 7, Duration: time.Second}
			m.Succeeded(context.Background(), &event.CommandSucceededEvent{CommandFinishedEvent: e})
			m.Succeeded(context.Background(), &event.CommandSucceededEvent{CommandFinishedEvent: e})
		})
	}
	wg.Wait()
	if len(m.pending) != 0 || len(o.spans) != 100 || len(o.histograms) != 100 {
		t.Fatalf("state/spans/histograms = %d/%d/%d", len(m.pending), len(o.spans), len(o.histograms))
	}
	for _, s := range o.spans {
		if s.ends != 1 {
			t.Fatalf("span ended %d times", s.ends)
		}
	}
}

func TestWriteErrorCode(t *testing.T) {
	for _, tc := range []struct {
		reply bson.D
		want  string
	}{
		{bson.D{}, ""},
		{bson.D{{Key: "writeErrors", Value: bson.A{}}}, ""},
		{bson.D{{Key: "writeErrors", Value: bson.A{"not a document"}}}, "write"},
		{bson.D{{Key: "writeErrors", Value: bson.A{bson.D{{Key: "code", Value: "secret"}}}}}, "write"},
		{bson.D{{Key: "writeErrors", Value: bson.A{bson.D{{Key: "code", Value: int64(11000)}}}}}, "11000"},
		{bson.D{{Key: "writeConcernError", Value: bson.D{{Key: "code", Value: int32(64)}}}}, "64"},
	} {
		raw, err := bson.Marshal(tc.reply)
		if err != nil {
			t.Fatal(err)
		}
		before := append([]byte(nil), raw...)
		if got := writeErrorCode("insert", raw); got != tc.want || !reflect.DeepEqual(before, raw) {
			t.Fatalf("code = %q want %q, reply mutated: %v", got, tc.want, !reflect.DeepEqual(before, raw))
		}
	}
}

func TestObserverClientBulkWrite(t *testing.T) {
	const secret = "distinctive-bulk-write-secret-245"
	reply := bson.D{
		{Key: "ok", Value: 1}, {Key: "nErrors", Value: int32(1)}, {Key: "nInserted", Value: int32(0)},
		{Key: "cursor", Value: bson.D{
			{Key: "id", Value: int64(0)}, {Key: "ns", Value: "admin.$cmd.bulkWrite"},
			{Key: "firstBatch", Value: bson.A{bson.D{
				{Key: "ok", Value: 0}, {Key: "idx", Value: int32(0)}, {Key: "code", Value: int32(11000)},
				{Key: "errmsg", Value: secret}, {Key: "keyValue", Value: bson.M{"_id": secret}}, {Key: "keyPattern", Value: bson.M{secret: 1}},
			}}},
		}},
	}
	o := &recordingObserver{}
	var results []*mongo.ClientBulkWriteResult
	var callErrors []error
	for _, observer := range []common.Observer{nil, o} {
		opts := observerOptions(WithObserver(observer))
		mockDeployment(opts, bson.D{{Key: "ok", Value: 1}}, reply)
		c, err := newClientWithOptions(context.Background(), "mongodb://localhost/test", true, opts)
		if err != nil {
			t.Fatal(err)
		}
		result, err := c.Connection.BulkWrite(context.Background(), []mongo.ClientBulkWrite{{
			Database: "test", Collection: "items", Model: mongo.NewClientInsertOneModel().SetDocument(bson.M{"_id": secret}),
		}})
		results = append(results, result)
		callErrors = append(callErrors, err)
		_ = c.Close(context.Background())
	}
	var bulkError mongo.ClientBulkWriteException
	if !errors.As(callErrors[1], &bulkError) || bulkError.WriteErrors[0].Code != 11000 {
		t.Fatalf("BulkWrite error = %v, want duplicate key", callErrors[1])
	}
	if !reflect.DeepEqual(results[0], results[1]) || !reflect.DeepEqual(callErrors[0], callErrors[1]) {
		t.Fatal("observer changed BulkWrite result or error")
	}
	checkObserved(t, o, 1, "bulkWrite", "write", "11000")
	assertPrivate(t, o, secret)
}

func TestObserverBulkWriteReplyScope(t *testing.T) {
	failed := bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: int32(123)}, {Key: "errmsg", Value: "distinctive-cursor-secret-245"}}
	for _, tc := range []struct {
		name, command string
		count         any
		batch         bson.A
		result, code  string
	}{
		{"first success then failure", "bulkWrite", int32(1), bson.A{bson.D{{Key: "ok", Value: 1}}, failed}, "write", "123"},
		{"error outside first batch", "bulkWrite", int32(1), bson.A{}, "write", "write"},
		{"malformed entry", "bulkWrite", int64(1), bson.A{"not a document", bson.D{}}, "write", "write"},
		{"missing error code", "bulkWrite", int32(1), bson.A{bson.D{{Key: "ok", Value: 0}}}, "write", "write"},
		{"zero errors", "bulkWrite", int32(0), bson.A{failed}, "ok", ""},
		{"invalid count", "bulkWrite", "distinctive-count-secret-245", bson.A{failed}, "ok", ""},
		{"find user data", "find", int32(1), bson.A{failed}, "ok", ""},
		{"aggregate user data", "aggregate", int32(1), bson.A{failed}, "ok", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := bson.Marshal(bson.D{
				{Key: "ok", Value: 1}, {Key: "code", Value: 456}, {Key: "nErrors", Value: tc.count},
				{Key: "cursor", Value: bson.D{{Key: "firstBatch", Value: tc.batch}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			before := append([]byte(nil), raw...)
			o := &recordingObserver{}
			m := newCommandMonitor(o)
			m.Started(context.Background(), &event.CommandStartedEvent{CommandName: tc.command, RequestID: 1})
			m.Succeeded(context.Background(), &event.CommandSucceededEvent{
				CommandFinishedEvent: event.CommandFinishedEvent{CommandName: tc.command, RequestID: 1}, Reply: raw,
			})
			checkObserved(t, o, 0, tc.command, tc.result, tc.code)
			if !reflect.DeepEqual(before, raw) || len(m.pending) != 0 {
				t.Fatal("reply mutated or command retained")
			}
			assertPrivate(t, o, "distinctive-cursor-secret-245", "distinctive-count-secret-245")
		})
	}
}

func TestObserverFindErrorShapedDocuments(t *testing.T) {
	o := &recordingObserver{}
	opts := observerOptions(WithObserver(o))
	doc := bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: int32(123)}, {Key: "nErrors", Value: int32(1)}}
	mockDeployment(opts, bson.D{{Key: "ok", Value: 1}}, bson.D{
		{Key: "ok", Value: 1}, {Key: "nErrors", Value: int32(1)}, {Key: "code", Value: int32(456)},
		{Key: "cursor", Value: bson.D{{Key: "id", Value: int64(0)}, {Key: "ns", Value: "test.items"}, {Key: "firstBatch", Value: bson.A{doc}}}},
	})
	c, err := newClientWithOptions(context.Background(), "mongodb://localhost/test", true, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(context.Background()) }()
	got, err := c.Find(context.Background(), "items", nil, nil)
	if err != nil || len(got) != 1 || got[0]["code"] != int32(123) || got[0]["ok"] != int32(0) {
		t.Fatalf("find = %v, %v", got, err)
	}
	checkObserved(t, o, 1, "find", "ok", "")
}
