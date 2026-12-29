package mongo

import (
	"context"
	"errors"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kelchy/go-lib/common"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

// Set MONGO_OBSERVER_TEST_URI only to a disposable local MongoDB started with
// enableTestCommands=1. This test changes failpoints and creates documents.
func TestObserverLocalMongo(t *testing.T) {
	uri := os.Getenv("MONGO_OBSERVER_TEST_URI")
	if uri == "" {
		t.Skip("requires an explicitly provisioned disposable local MongoDB")
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Hostname() != "127.0.0.1" || parsed.Path != "/observer_test" {
		t.Fatal("fixture URI must use 127.0.0.1 and /observer_test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	control, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = control.Disconnect(context.Background()) }()
	failpoint := func(data bson.D) {
		t.Helper()
		err := control.Database("admin").RunCommand(ctx, bson.D{
			{Key: "configureFailPoint", Value: "failCommand"},
			{Key: "mode", Value: bson.D{{Key: "times", Value: 1}}},
			{Key: "data", Value: data},
		}).Err()
		if err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		_ = control.Database("admin").RunCommand(context.Background(), bson.D{
			{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"},
		}).Err()
	}()

	t.Run("constructors", func(t *testing.T) {
		noDatabase := *parsed
		noDatabase.Path = "/"
		c, err := New(noDatabase.String())
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Close(ctx)
		if _, err := NewContext(ctx, noDatabase.String()); err == nil {
			t.Fatal("NewContext accepted URI without database")
		}
		if _, err := NewWithOptions(ctx, noDatabase.String()); err == nil {
			t.Fatal("NewWithOptions accepted URI without database")
		}
		for _, construct := range []func() (Client, error){
			func() (Client, error) { return NewContext(ctx, uri) },
			func() (Client, error) { return NewWithOptions(ctx, uri) },
			func() (Client, error) { return NewWithOptions(ctx, uri, WithObserver(nil)) },
		} {
			c, err := construct()
			if err != nil || c.Db.Name() != "observer_test" {
				t.Fatalf("constructor failed: %v", err)
			}
			_ = c.Close(ctx)
		}
	})

	if err := control.Database("observer_test").Drop(ctx); err != nil {
		t.Fatal(err)
	}
	o := &recordingObserver{}
	c, err := NewWithOptions(ctx, uri, WithObserver(o))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(context.Background()) }()
	const secret = "distinctive-real-document-secret-245"
	col := c.Db.Collection("observer_items")
	if _, err := col.InsertOne(ctx, bson.D{{Key: "_id", Value: secret}}); err != nil {
		t.Fatal(err)
	}
	if _, err := col.InsertOne(ctx, bson.D{{Key: "_id", Value: secret}}); !IsDuplicateKeyError(err) {
		t.Fatalf("duplicate insert: %v", err)
	}
	if err := col.FindOneAndUpdate(ctx, bson.M{"marker": "missing"}, bson.M{"$set": bson.M{"_id": secret}}, options.FindOneAndUpdate().SetUpsert(true)).Err(); !IsDuplicateKeyError(err) {
		t.Fatalf("duplicate findAndModify: %v", err)
	}
	checkObserved(t, o, 2, "insert", "write", "11000")
	checkObserved(t, o, 3, "findAndModify", "command", "11000")

	failpoint(bson.D{{Key: "failCommands", Value: bson.A{"insert"}}, {Key: "writeConcernError", Value: bson.D{
		{Key: "code", Value: 100}, {Key: "errmsg", Value: "distinctive-real-concern-secret-245"},
	}}})
	if _, err := col.InsertOne(ctx, bson.D{{Key: "_id", Value: "concern"}}); err == nil {
		t.Fatal("write concern error missing")
	}
	checkObserved(t, o, 4, "insert", "write", "100")

	failpoint(bson.D{{Key: "failCommands", Value: bson.A{"find"}}, {Key: "blockConnection", Value: true}, {Key: "blockTimeMS", Value: 500}})
	timeoutCtx, timeoutCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	err = col.FindOne(timeoutCtx, bson.M{"_id": secret}).Err()
	timeoutCancel()
	if !mongo.IsTimeout(err) {
		t.Fatalf("timeout: %v", err)
	}
	checkObserved(t, o, 5, "find", "timeout", "timeout")

	failpoint(bson.D{{Key: "failCommands", Value: bson.A{"find"}}, {Key: "closeConnection", Value: true}})
	if err := col.FindOne(ctx, bson.M{"_id": secret}).Err(); !mongo.IsNetworkError(err) {
		t.Fatalf("network failure: %v", err)
	}
	checkObserved(t, o, 6, "find", "network", "network")

	// Unacknowledged writes get a synthetic success, not a server result.
	unack := c.Db.Collection("observer_items", options.Collection().SetWriteConcern(writeconcern.Unacknowledged()))
	if _, err := unack.InsertOne(ctx, bson.D{{Key: "_id", Value: "unack"}}); err != nil {
		t.Fatal(err)
	}
	checkObserved(t, o, 7, "insert", "ok", "")

	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			if err := c.Ready(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, span := range o.spans {
		if span.ends != 1 {
			t.Fatalf("live span %q ended %d times", span.name, span.ends)
		}
	}
	assertPrivate(t, o, secret, "distinctive-real-concern-secret-245", uri)

	// Cancellation after Started exercises the driver's context check and still
	// publishes a failed event before returning, even if no bytes are written.
	cancelObserver := &cancelingObserver{recordingObserver: &recordingObserver{}}
	cancelClient, err := NewWithOptions(ctx, uri, WithObserver(cancelObserver))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cancelClient.Close(context.Background()) }()
	cancelCtx, cancelCommand := context.WithCancel(ctx)
	cancelObserver.cancel = cancelCommand
	defer cancelCommand()
	err = cancelClient.Db.Collection("observer_items").FindOne(cancelCtx, bson.M{}).Err()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	checkObserved(t, cancelObserver.recordingObserver, 1, "find", "canceled", "canceled")

	// Disconnect from Started closes the socket before compression and I/O.
	// Valid URI compressors must still produce one matching failure event.
	disconnectObserver := &cancelingObserver{recordingObserver: &recordingObserver{}}
	disconnectClient, err := NewWithOptions(ctx, uri, WithObserver(disconnectObserver))
	if err != nil {
		t.Fatal(err)
	}
	disconnectObserver.cancel = func() { _ = disconnectClient.Close(context.Background()) }
	if err := disconnectClient.Db.Collection("observer_items").FindOne(ctx, bson.M{}).Err(); err == nil {
		t.Fatal("command succeeded after disconnect")
	}
	checkObserved(t, disconnectObserver.recordingObserver, 1, "find", "network", "network")
}

type cancelingObserver struct {
	*recordingObserver
	cancel func()
}

func (o *cancelingObserver) Start(ctx context.Context, name string, attrs ...common.Attr) (context.Context, common.Span) {
	ctx, span := o.recordingObserver.Start(ctx, name, attrs...)
	if o.cancel != nil && strings.HasSuffix(name, ".find") {
		o.cancel()
	}
	return ctx, span
}

func TestObserverLocalClientBulkWrite(t *testing.T) {
	uri := os.Getenv("MONGO_OBSERVER_TEST_URI")
	if uri == "" {
		t.Skip("requires an explicitly provisioned disposable local MongoDB 8.0+")
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Hostname() != "127.0.0.1" || parsed.Path != "/observer_test" {
		t.Fatal("fixture URI must use 127.0.0.1 and /observer_test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	control, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = control.Disconnect(context.Background()) }()
	collection := control.Database("observer_test").Collection("observer_bulk_items")
	if err := collection.Drop(ctx); err != nil {
		t.Fatal(err)
	}
	const secret = "distinctive-live-bulk-secret-245"
	if _, err := collection.InsertOne(ctx, bson.M{"_id": secret}); err != nil {
		t.Fatal(err)
	}
	o := &recordingObserver{}
	var results []*mongo.ClientBulkWriteResult
	var callErrors []error
	for _, observer := range []common.Observer{nil, o} {
		c, err := NewWithOptions(ctx, uri, WithObserver(observer))
		if err != nil {
			t.Fatal(err)
		}
		result, err := c.Connection.BulkWrite(ctx, []mongo.ClientBulkWrite{{
			Database: "observer_test", Collection: "observer_bulk_items",
			Model: mongo.NewClientInsertOneModel().SetDocument(bson.M{"_id": secret}),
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
		t.Fatalf("observer changed BulkWrite result or error: %v / %v, %v / %v", results[0], results[1], callErrors[0], callErrors[1])
	}
	checkObserved(t, o, 1, "bulkWrite", "write", "11000")
	assertPrivate(t, o, secret, uri)
}
