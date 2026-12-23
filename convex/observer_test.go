package convex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/kelchy/go-lib/common"
	"github.com/kelchy/go-lib/log"
)

type recordedSpan struct {
	name   string
	attrs  map[string]interface{}
	err    error
	status common.SpanStatus
	ended  bool
}

func (s *recordedSpan) SetAttributes(attrs ...common.Attr) {
	for _, attr := range attrs {
		s.attrs[attr.Key] = attr.Value
	}
}
func (s *recordedSpan) RecordError(err error)          { s.err = err }
func (s *recordedSpan) SetStatus(st common.SpanStatus) { s.status = st }
func (s *recordedSpan) End()                           { s.ended = true }

type recordedHistogram struct {
	name  string
	value float64
	attrs map[string]interface{}
}

type recordingObserver struct {
	mu         sync.Mutex
	spans      []*recordedSpan
	histograms []recordedHistogram
	injected   bool
}

func (o *recordingObserver) Start(ctx context.Context, name string, attrs ...common.Attr) (context.Context, common.Span) {
	span := &recordedSpan{name: name, attrs: map[string]interface{}{}}
	span.SetAttributes(attrs...)
	o.mu.Lock()
	o.spans = append(o.spans, span)
	o.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	return ctx, span
}

func (o *recordingObserver) Histogram(_ context.Context, name string, value float64, attrs ...common.Attr) {
	h := recordedHistogram{name: name, value: value, attrs: map[string]interface{}{}}
	for _, attr := range attrs {
		h.attrs[attr.Key] = attr.Value
	}
	o.mu.Lock()
	o.histograms = append(o.histograms, h)
	o.mu.Unlock()
}

func (o *recordingObserver) Inject(_ context.Context, header http.Header) {
	o.mu.Lock()
	o.injected = true
	o.mu.Unlock()
	header.Set("Traceparent", "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01")
}

func (o *recordingObserver) lastSpan(t *testing.T) *recordedSpan {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.spans) == 0 {
		t.Fatal("no spans recorded")
	}
	return o.spans[len(o.spans)-1]
}

func TestObserverSpans(t *testing.T) {
	ts := newTestServer(t)
	observer := &recordingObserver{}
	client, err := NewWithOptions(context.Background(), ts.URL,
		WithAdminAuth("secret-admin-key", map[string]interface{}{"subject": "secret-acting-as"}),
		WithObserver(observer))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := New(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	if plain == client {
		t.Fatal("different observer options must not share a singleton")
	}
	again, err := NewWithOptions(context.Background(), ts.URL,
		WithAdminAuth("secret-admin-key", map[string]interface{}{"subject": "secret-acting-as"}),
		WithObserver(observer))
	if err != nil {
		t.Fatal(err)
	}
	if again != client {
		t.Fatal("same observer options must share a singleton")
	}

	var out map[string]interface{}
	if err := client.QueryInto(context.Background(), "messages:list",
		Args{"body": "secret-arg"}, &out); err != nil {
		t.Fatal(err)
	}
	span := observer.lastSpan(t)
	if span.name != "convex.query" || !span.ended || span.err != nil ||
		span.status != common.SpanStatusSuccess {
		t.Fatalf("span = %+v", span)
	}
	want := map[string]interface{}{
		common.SpanKindAttr:    "client",
		"convex.kind":          "query",
		"convex.function.path": "messages:list",
		"server.address":       "127.0.0.1",
		"convex.result":        "ok",
	}
	for key, value := range want {
		if span.attrs[key] != value {
			t.Fatalf("attr %s = %v, want %v (all %v)", key, span.attrs[key], value, span.attrs)
		}
	}
	if _, ok := span.attrs["convex.component.path"]; ok {
		t.Fatal("component path recorded when unset")
	}
	if _, ok := span.attrs["error.type"]; ok {
		t.Fatal("error.type recorded on success")
	}
	if len(observer.histograms) != 1 {
		t.Fatalf("histograms = %v", observer.histograms)
	}
	h := observer.histograms[0]
	if h.name != "convex.call.duration" || h.value < 0 ||
		h.attrs["convex.kind"] != "query" || h.attrs["convex.result"] != "ok" {
		t.Fatalf("histogram = %+v", h)
	}
	if !observer.injected {
		t.Fatal("trace context was not injected")
	}
	// Nothing secret or data-bearing anywhere in telemetry.
	telemetry := fmt.Sprintf("%v %v", span.attrs, h.attrs)
	for _, secret := range []string{"secret-arg", "secret-admin-key", "secret-acting-as"} {
		if strings.Contains(telemetry, secret) {
			t.Fatalf("telemetry leaked %q: %s", secret, telemetry)
		}
	}

	// Every kind gets its own span name; Function carries the component.
	if _, err := client.Mutation(context.Background(), "messages:send", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Action(context.Background(), "actions:send", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Function(context.Background(), "components/chat", "messages:list", nil); err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, s := range observer.spans {
		names = append(names, s.name)
	}
	if got := strings.Join(names, ","); got != "convex.query,convex.mutation,convex.action,convex.function" {
		t.Fatalf("span names = %s", got)
	}
	if got := observer.lastSpan(t).attrs["convex.component.path"]; got != "components/chat" {
		t.Fatalf("component path = %v", got)
	}
}

func TestObserverErrorOutcomes(t *testing.T) {
	ts := newTestServer(t)
	observer := &recordingObserver{}
	client, err := NewWithOptions(context.Background(), ts.URL, WithObserver(observer))
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		handler func(w http.ResponseWriter, r *http.Request, body []byte)
		call    func() error
		outcome string
	}{
		{"function", func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			w.WriteHeader(560)
			_, _ = w.Write([]byte(`{"status":"error","errorMessage":"boom"}`))
		}, func() error {
			_, err := client.Query(context.Background(), "messages:list", nil)
			return err
		}, "function"},
		{"http", func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`down`))
		}, func() error {
			_, err := client.Query(context.Background(), "messages:list", nil)
			return err
		}, "http"},
		{"protocol", func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			_, _ = w.Write([]byte(`not json`))
		}, func() error {
			_, err := client.Query(context.Background(), "messages:list", nil)
			return err
		}, "protocol"},
		{"invalid path", nil, func() error {
			_, err := client.Query(context.Background(), " ", nil)
			return err
		}, "invalid"},
		{"invalid args", nil, func() error {
			_, err := client.Query(context.Background(), "messages:list", Args{"x": make(chan int)})
			return err
		}, "invalid"},
	}
	for _, tc := range cases {
		ts.mu.Lock()
		ts.handler = tc.handler
		ts.mu.Unlock()
		if err := tc.call(); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
		span := observer.lastSpan(t)
		if span.attrs["convex.result"] != tc.outcome || span.attrs["error.type"] != tc.outcome ||
			span.err == nil || span.status != common.SpanStatusFailure || !span.ended {
			t.Fatalf("%s: span = %+v attrs=%v", tc.name, span, span.attrs)
		}
		h := observer.histograms[len(observer.histograms)-1]
		if h.attrs["convex.result"] != tc.outcome {
			t.Fatalf("%s: histogram = %+v", tc.name, h)
		}
	}
	ts.mu.Lock()
	ts.handler = nil
	ts.mu.Unlock()

	// Transport failure and closed client classify too.
	l, _ := log.New("")
	dead := &Client{URI: "http://127.0.0.1:1", httpClient: &http.Client{}, log: l,
		mutationSem: make(chan struct{}, 1), observer: observer}
	if _, err := dead.Query(context.Background(), "messages:list", nil); err == nil {
		t.Fatal("expected transport error")
	}
	if got := observer.lastSpan(t).attrs["convex.result"]; got != "transport" {
		t.Fatalf("transport outcome = %v", got)
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Query(context.Background(), "messages:list", nil); err == nil {
		t.Fatal("expected closed error")
	}
	if got := observer.lastSpan(t).attrs["convex.result"]; got != "closed" {
		t.Fatalf("closed outcome = %v", got)
	}
}

func TestObserverQueuedMutationCanceled(t *testing.T) {
	ts := newTestServer(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	ts.mu.Lock()
	ts.handler = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		close(entered)
		<-release
		_, _ = w.Write([]byte(`{"status":"success","value":{"ok":true}}`))
	}
	ts.mu.Unlock()
	observer := &recordingObserver{}
	client, err := NewWithOptions(context.Background(), ts.URL, WithObserver(observer))
	if err != nil {
		t.Fatal(err)
	}

	first := make(chan error, 1)
	go func() {
		_, err := client.Mutation(context.Background(), "messages:send", nil)
		first <- err
	}()
	<-entered // first mutation holds the queue inside the handler

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Mutation(ctx, "messages:send", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued mutation err = %v, want context.Canceled", err)
	}
	span := observer.lastSpan(t)
	if span.name != "convex.mutation" || span.attrs["convex.result"] != "canceled" ||
		span.attrs["error.type"] != "canceled" || !errors.Is(span.err, context.Canceled) ||
		span.status != common.SpanStatusFailure || !span.ended {
		t.Fatalf("canceled span = %+v attrs=%v", span, span.attrs)
	}
	h := observer.histograms[len(observer.histograms)-1]
	if h.name != "convex.call.duration" || h.attrs["convex.kind"] != "mutation" ||
		h.attrs["convex.result"] != "canceled" {
		t.Fatalf("canceled histogram = %+v", h)
	}

	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if len(observer.spans) != 2 || len(observer.histograms) != 2 {
		t.Fatalf("spans=%d histograms=%d, want 2 each", len(observer.spans), len(observer.histograms))
	}
	if got := observer.spans[0].attrs["convex.result"]; got != "ok" {
		t.Fatalf("first mutation result = %v, want ok", got)
	}
}

func TestObserverNilAndSetObserver(t *testing.T) {
	ts := newTestServer(t)
	client, err := New(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	// Nil observer (the default) is a no-op and calls still work.
	if _, err := client.Query(context.Background(), "messages:list", nil); err != nil {
		t.Fatal(err)
	}
	observer := &recordingObserver{}
	client.SetObserver(observer)
	if _, err := client.Query(context.Background(), "messages:list", nil); err != nil {
		t.Fatal(err)
	}
	if len(observer.spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(observer.spans))
	}
	client.SetObserver(nil)
	if _, err := client.Query(context.Background(), "messages:list", nil); err != nil {
		t.Fatal(err)
	}
	if len(observer.spans) != 1 {
		t.Fatalf("spans after nil = %d, want 1", len(observer.spans))
	}
}

type valueObserver struct{ name string }

func (valueObserver) Start(ctx context.Context, _ string, _ ...common.Attr) (context.Context, common.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	return ctx, common.NoopSpan{}
}
func (valueObserver) Histogram(context.Context, string, float64, ...common.Attr) {}

func TestObserverKey(t *testing.T) {
	if observerKey(nil) != "" {
		t.Fatal("nil observer key must be empty")
	}
	pointer := &recordingObserver{}
	first := observerKey(pointer)
	if first != observerKey(pointer) || first == observerKey(&recordingObserver{}) {
		t.Fatal("pointer observer keys must be stable and distinct")
	}
	valueKey := observerKey(valueObserver{"a"})
	if valueKey != observerKey(valueObserver{"a"}) || valueKey == observerKey(valueObserver{"b"}) {
		t.Fatal("value observer keys must be stable and distinct")
	}
}
