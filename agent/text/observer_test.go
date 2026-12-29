package text

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/kelchy/go-lib/common"
)

type recordedSpan struct {
	name   string
	parent string
	attrs  map[string]interface{}
	err    error
	status common.SpanStatus
	ended  bool
}

func (s *recordedSpan) SetAttributes(attrs ...common.Attr) {
	for _, a := range attrs {
		s.attrs[a.Key] = a.Value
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

type spanCtxKey struct{}

// recordingObserver records spans with their parent span name, so
// tests can assert trace parentage without an otel dependency.
type recordingObserver struct {
	mu         sync.Mutex
	spans      []*recordedSpan
	histograms []recordedHistogram
}

func (o *recordingObserver) Start(ctx context.Context, name string, attrs ...common.Attr) (context.Context, common.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	parent, _ := ctx.Value(spanCtxKey{}).(string)
	span := &recordedSpan{name: name, parent: parent, attrs: map[string]interface{}{}}
	span.SetAttributes(attrs...)
	o.mu.Lock()
	o.spans = append(o.spans, span)
	o.mu.Unlock()
	return context.WithValue(ctx, spanCtxKey{}, name), span
}

func (o *recordingObserver) Histogram(_ context.Context, name string, value float64, attrs ...common.Attr) {
	h := recordedHistogram{name: name, value: value, attrs: map[string]interface{}{}}
	for _, a := range attrs {
		h.attrs[a.Key] = a.Value
	}
	o.mu.Lock()
	o.histograms = append(o.histograms, h)
	o.mu.Unlock()
}

func (o *recordingObserver) find(name string) *recordedSpan {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, s := range o.spans {
		if s.name == name {
			return s
		}
	}
	return nil
}

// plainRecordingObserver has no Inject capability.
type plainRecordingObserver struct{ recordingObserver }

// injectingRecordingObserver also propagates trace context.
type injectingRecordingObserver struct {
	recordingObserver
	injectedParent string
}

func (o *injectingRecordingObserver) Inject(ctx context.Context, header http.Header) {
	o.injectedParent, _ = ctx.Value(spanCtxKey{}).(string)
	header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
}

func TestRESTObserverSuccessAndInject(t *testing.T) {
	var gotTraceparent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("traceparent")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	observer := &injectingRecordingObserver{}
	ch, err := NewRESTChannel(server.URL, "key",
		WithSendPath("/send/123?token=secret"), WithObserver(observer))
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.WriteMessage(context.Background(), Message{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if gotTraceparent == "" {
		t.Fatal("traceparent not injected")
	}
	if observer.injectedParent != http.MethodPost {
		t.Fatalf("inject parent %q, want the client span context", observer.injectedParent)
	}
	if len(observer.spans) != 1 || len(observer.histograms) != 1 {
		t.Fatalf("spans %d histograms %d", len(observer.spans), len(observer.histograms))
	}
	span := observer.spans[0]
	if span.name != http.MethodPost || !span.ended || span.status != common.SpanStatusSuccess || span.err != nil {
		t.Fatalf("span %+v", span)
	}
	if span.attrs[common.SpanKindAttr] != "client" ||
		span.attrs["http.request.method"] != http.MethodPost ||
		span.attrs["url.scheme"] != "http" ||
		span.attrs["server.address"] != "127.0.0.1" ||
		span.attrs["http.response.status_code"] != http.StatusOK {
		t.Fatalf("attrs %v", span.attrs)
	}
	if _, ok := span.attrs["server.port"]; !ok {
		t.Fatalf("server.port missing: %v", span.attrs)
	}
	for k, v := range span.attrs {
		if s, ok := v.(string); ok && (strings.Contains(s, "secret") || strings.Contains(s, "123")) {
			t.Fatalf("attr %s leaks path/query: %v", k, v)
		}
	}
	h := observer.histograms[0]
	if h.name != "http.client.request.duration" || h.value < 0 ||
		h.attrs["http.request.method"] != http.MethodPost ||
		h.attrs["http.response.status_code"] != http.StatusOK {
		t.Fatalf("histogram %+v", h)
	}
}

func TestRESTObserverErrorStatus(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusBadGateway} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "nope", code)
		}))
		observer := &plainRecordingObserver{}
		ch, err := NewRESTChannel(server.URL, "", WithObserver(observer))
		if err != nil {
			t.Fatal(err)
		}
		err = ch.WriteMessage(context.Background(), Message{Text: "hi"})
		server.Close()
		if err == nil {
			t.Fatalf("status %d accepted", code)
		}
		span := observer.spans[0]
		if span.status != common.SpanStatusFailure || span.err != nil || !span.ended {
			t.Fatalf("span %+v", span)
		}
		if span.attrs["http.response.status_code"] != code || span.attrs["error.type"] == nil {
			t.Fatalf("attrs %v", span.attrs)
		}
		if len(observer.histograms) != 1 ||
			observer.histograms[0].attrs["http.response.status_code"] != code {
			t.Fatalf("histograms %+v", observer.histograms)
		}
	}
}

func TestRESTObserverTransportAndRequestErrors(t *testing.T) {
	observer := &plainRecordingObserver{}
	down, err := NewRESTChannel("http://127.0.0.1:1", "", WithObserver(observer))
	if err != nil {
		t.Fatal(err)
	}
	if err := down.WriteMessage(context.Background(), Message{Text: "hi"}); err == nil {
		t.Fatal("down gateway accepted")
	}
	span := observer.spans[0]
	if span.status != common.SpanStatusFailure || span.err == nil ||
		span.attrs["error.type"] != "transport" {
		t.Fatalf("span %+v attrs %v", span, span.attrs)
	}
	if _, ok := span.attrs["http.response.status_code"]; ok {
		t.Fatalf("no status expected: %v", span.attrs)
	}

	bad, err := NewRESTChannel("://bad url", "", WithObserver(observer))
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.WriteMessage(context.Background(), Message{Text: "hi"}); err == nil {
		t.Fatal("bad URL accepted")
	}
	span = observer.spans[1]
	if span.status != common.SpanStatusFailure || span.err == nil {
		t.Fatalf("span %+v", span)
	}
	if _, ok := span.attrs["url.scheme"]; ok {
		t.Fatalf("unparseable URL must record no scheme: %v", span.attrs)
	}
	if len(observer.histograms) != 2 {
		t.Fatalf("histograms %d, want one per send even on error", len(observer.histograms))
	}
}

func TestRESTObserverNilDefaultUnchanged(t *testing.T) {
	var gotTraceparent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("traceparent")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	// No observer: no traceparent, send unchanged. Nil ctx tolerated.
	ch, err := NewRESTChannel(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.WriteMessage(nil, Message{Text: "hi"}); err != nil { //nolint:staticcheck // nil ctx tolerated
		t.Fatal(err)
	}
	if gotTraceparent != "" {
		t.Fatalf("traceparent %q without observer", gotTraceparent)
	}

	// Explicit nil observer behaves the same.
	observer := &injectingRecordingObserver{}
	ch, err = NewRESTChannel(server.URL, "", WithObserver(observer), WithObserver(nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.WriteMessage(context.Background(), Message{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if gotTraceparent != "" || len(observer.spans) != 0 || len(observer.histograms) != 0 {
		t.Fatalf("nil observer emitted: traceparent %q spans %d histograms %d",
			gotTraceparent, len(observer.spans), len(observer.histograms))
	}
}

func TestRESTStartSpanURLBranches(t *testing.T) {
	observer := &plainRecordingObserver{}
	ch, err := NewRESTChannel("http://example.com", "", WithObserver(observer))
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		"example.com/path", // no scheme/host
		"http://example.com:99999999999999999999/path", // port overflows Atoi
		"https://example.com/path",                     // no port
	} {
		_, span := ch.startSpan(context.Background(), target)
		span.End()
	}
	if _, ok := observer.spans[0].attrs["server.address"]; ok {
		t.Fatalf("relative URL attrs %v", observer.spans[0].attrs)
	}
	if _, ok := observer.spans[1].attrs["server.port"]; ok {
		t.Fatalf("overflow port attrs %v", observer.spans[1].attrs)
	}
	if observer.spans[2].attrs["url.scheme"] != "https" ||
		observer.spans[2].attrs["server.address"] != "example.com" {
		t.Fatalf("attrs %v", observer.spans[2].attrs)
	}
}

// TestBridgeReplySendJoinsTurnTrace: with the same observer on the
// session Config and the REST channel, the reply send's client
// span parents to the session's invoke_agent span, and the
// gateway receives traceparent.
func TestBridgeReplySendJoinsTurnTrace(t *testing.T) {
	posted := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posted <- r.Header.Get("traceparent")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	observer := &injectingRecordingObserver{}
	p, err := NewPipeline(harness(t, fakeModel{}))
	if err != nil {
		t.Fatal(err)
	}
	s, err := p.Connect(context.Background(), Config{
		SessionID: "trace", Observer: observer,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ch, err := NewRESTChannel(server.URL, "key", WithObserver(observer))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Bridge(ctx, ch, s) }()
	req := httptest.NewRequest(http.MethodPost, "/webhook",
		strings.NewReader(`{"id":"1","from":"+200","text":"hello"}`))
	ch.WebhookHandler().ServeHTTP(httptest.NewRecorder(), req)
	if traceparent := <-posted; traceparent == "" {
		t.Fatal("gateway received no traceparent")
	}
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	send := observer.find(http.MethodPost)
	if send == nil {
		t.Fatalf("no client span in %+v", observer.spans)
	}
	if send.parent != "invoke_agent" {
		t.Fatalf("client span parent %q, want invoke_agent (spans %+v)", send.parent, observer.spans)
	}
	sends := 0
	for _, h := range observer.histograms {
		if h.name == "http.client.request.duration" {
			sends++
		}
	}
	if sends != 1 {
		t.Fatalf("send histograms %d in %+v", sends, observer.histograms)
	}
}

// TestWriteReplyContextFallback covers Bridge writing for a
// session whose events carry no context.
func TestWriteReplyContextFallback(t *testing.T) {
	ch := &fakeChannel{}
	if err := writeReply(context.Background(), ch, Event{}, Message{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if len(ch.out) != 1 || ch.out[0].Text != "hi" {
		t.Fatalf("out %+v", ch.out)
	}
	// A session-context reply still cancels with Bridge's context.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	blocking := &blockingChannel{}
	err := writeReply(ctx, blocking, Event{ctx: context.Background()}, Message{Text: "hi"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want context canceled", err)
	}
}

type blockingChannel struct{}

func (blockingChannel) ReadMessage(ctx context.Context) (Message, error) {
	<-ctx.Done()
	return Message{}, ctx.Err()
}

func (blockingChannel) WriteMessage(ctx context.Context, _ Message) error {
	<-ctx.Done()
	return ctx.Err()
}
