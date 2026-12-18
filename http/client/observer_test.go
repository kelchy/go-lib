package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kelchy/go-lib/common"
)

type fakeSpan struct {
	name   string
	attrs  map[string]interface{}
	err    error
	status common.SpanStatus
	ended  bool
}

func (s *fakeSpan) SetAttributes(attrs ...common.Attr) {
	for _, a := range attrs {
		s.attrs[a.Key] = a.Value
	}
}
func (s *fakeSpan) RecordError(err error)          { s.err = err }
func (s *fakeSpan) SetStatus(st common.SpanStatus) { s.status = st }
func (s *fakeSpan) End()                           { s.ended = true }

type histogram struct {
	name  string
	value float64
	attrs map[string]interface{}
}

type recorder struct {
	spans      []*fakeSpan
	histograms []histogram
}

func (r *recorder) Start(ctx context.Context, name string, attrs ...common.Attr) (context.Context, common.Span) {
	span := &fakeSpan{name: name, attrs: map[string]interface{}{}}
	span.SetAttributes(attrs...)
	r.spans = append(r.spans, span)
	return context.WithValue(ctx, struct{ k string }{"span"}, name), span
}

func (r *recorder) Histogram(_ context.Context, name string, value float64, attrs ...common.Attr) {
	h := histogram{name: name, value: value, attrs: map[string]interface{}{}}
	for _, a := range attrs {
		h.attrs[a.Key] = a.Value
	}
	r.histograms = append(r.histograms, h)
}

// plainObserver has no Inject capability.
type plainObserver struct{ recorder }

// injectingObserver also propagates trace context.
type injectingObserver struct {
	recorder
	injectedCtx context.Context
}

func (o *injectingObserver) Inject(ctx context.Context, header http.Header) {
	o.injectedCtx = ctx
	header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
}

func testClient(t *testing.T, observer common.Observer) Client {
	t.Helper()
	c, err := New()
	if err != nil {
		t.Fatal(err)
	}
	c.SetLogger("erroronly")
	c.SetObserver(observer)
	return c
}

func TestObserverSuccessAndInject(t *testing.T) {
	var gotTraceparent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("traceparent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	observer := &injectingObserver{}
	c := testClient(t, observer)
	res := c.Get(context.Background(), server.URL+"/users/123?token=secret", nil, nil)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if gotTraceparent == "" {
		t.Fatal("traceparent not injected")
	}
	if observer.injectedCtx == nil || observer.injectedCtx.Value(struct{ k string }{"span"}) != "GET" {
		t.Fatal("inject did not receive the span context")
	}
	if len(observer.spans) != 1 || len(observer.histograms) != 1 {
		t.Fatalf("spans %d histograms %d", len(observer.spans), len(observer.histograms))
	}
	span := observer.spans[0]
	if span.name != "GET" || !span.ended || span.status != common.SpanStatusSuccess || span.err != nil {
		t.Fatalf("span %+v", span)
	}
	if span.attrs[common.SpanKindAttr] != "client" ||
		span.attrs["http.request.method"] != "GET" ||
		span.attrs["url.scheme"] != "http" ||
		span.attrs["server.address"] != "127.0.0.1" ||
		span.attrs["http.response.status_code"] != 200 {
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
	if h.name != "http.client.request.duration" || h.attrs["http.response.status_code"] != 200 {
		t.Fatalf("histogram %+v", h)
	}
	if h.attrs["server.address"] != span.attrs["server.address"] ||
		h.attrs["server.port"] != span.attrs["server.port"] {
		t.Fatalf("histogram server attrs %v, span %v", h.attrs, span.attrs)
	}
	for k, v := range h.attrs {
		if str, ok := v.(string); ok && (strings.Contains(str, "secret") || strings.Contains(str, "123")) {
			t.Fatalf("histogram attr %s leaks path/query: %v", k, v)
		}
	}
}

func TestObserverErrorStatus(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{}`))
		}))
		observer := &plainObserver{}
		c := testClient(t, observer)
		res := c.Post(context.Background(), server.URL, []byte(`{}`), nil)
		server.Close()
		if res.Response.StatusCode != code {
			t.Fatalf("status %d", res.Response.StatusCode)
		}
		span := observer.spans[0]
		if span.name != "POST" || span.status != common.SpanStatusFailure || span.err != nil {
			t.Fatalf("span %+v", span)
		}
		if span.attrs["error.type"] == nil || span.attrs["http.response.status_code"] != code {
			t.Fatalf("attrs %v", span.attrs)
		}
	}
}

func TestObserverTransportError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	url := server.URL
	server.Close()

	observer := &plainObserver{}
	c := testClient(t, observer)
	res := c.Get(context.Background(), url, nil, nil)
	if res.Error == nil {
		t.Fatal("expected transport error")
	}
	span := observer.spans[0]
	if span.status != common.SpanStatusFailure || span.err == nil || span.attrs["error.type"] != "transport" {
		t.Fatalf("span %+v attrs %v", span, span.attrs)
	}
	if _, ok := span.attrs["http.response.status_code"]; ok {
		t.Fatalf("no status expected: %v", span.attrs)
	}
	if len(observer.histograms) != 1 {
		t.Fatal("histogram missing on error")
	}
	if h := observer.histograms[0]; h.attrs["server.address"] != "127.0.0.1" || h.attrs["server.port"] == nil {
		t.Fatalf("histogram server attrs on transport error %v", h.attrs)
	}
}

func TestObserverBadURLAndOtherMethod(t *testing.T) {
	observer := &plainObserver{}
	c := testClient(t, observer)
	res := c.Get(context.Background(), "://bad url", nil, nil)
	if res.Error == nil {
		t.Fatal("expected request error")
	}
	span := observer.spans[0]
	if span.status != common.SpanStatusFailure || span.err == nil {
		t.Fatalf("span %+v", span)
	}
	if _, ok := span.attrs["url.scheme"]; ok {
		t.Fatalf("unparseable URL must record no scheme: %v", span.attrs)
	}
	if h := observer.histograms[0]; h.attrs["server.address"] != nil || h.attrs["server.port"] != nil {
		t.Fatalf("unparseable URL histogram server attrs %v", h.attrs)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	res = c.req(context.Background(), "BREW", server.URL, nil, nil)
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if got := observer.spans[1].name; got != "_OTHER" {
		t.Fatalf("span name %q", got)
	}
}

func TestStartSpanURLBranches(t *testing.T) {
	observer := &plainObserver{}
	c := testClient(t, observer)
	for _, target := range []string{
		"example.com/path", // no scheme/host
		"http://example.com:99999999999999999999/path", // port overflows Atoi
		"https://example.com/path",                     // no port
	} {
		_, span, _ := c.startSpan(context.Background(), "GET", target)
		span.End()
	}
	if _, ok := observer.spans[0].attrs["server.address"]; ok {
		t.Fatalf("relative URL attrs %v", observer.spans[0].attrs)
	}
	if _, ok := observer.spans[1].attrs["server.port"]; ok {
		t.Fatalf("overflow port attrs %v", observer.spans[1].attrs)
	}
	if observer.spans[2].attrs["url.scheme"] != "https" {
		t.Fatalf("attrs %v", observer.spans[2].attrs)
	}

	// No explicit port: histogram carries address only.
	ctx, span, serverAttrs := c.startSpan(context.Background(), "GET", "https://example.com/path")
	c.finishSpan(ctx, span, "GET", 200, time.Now(), nil, serverAttrs)
	h := observer.histograms[len(observer.histograms)-1]
	if h.attrs["server.address"] != "example.com" {
		t.Fatalf("histogram server.address %v", h.attrs)
	}
	if _, ok := h.attrs["server.port"]; ok {
		t.Fatalf("histogram must have no server.port without explicit port: %v", h.attrs)
	}
}

func TestObserverNilDefaultAndReset(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	c, err := New()
	if err != nil {
		t.Fatal(err)
	}
	c.SetLogger("erroronly")
	if res := c.Get(context.Background(), server.URL, nil, nil); res.Error != nil {
		t.Fatal(res.Error)
	}
	observer := &plainObserver{}
	c.SetObserver(observer)
	c.SetObserver(nil)
	if res := c.Get(context.Background(), server.URL, nil, nil); res.Error != nil {
		t.Fatal(res.Error)
	}
	if len(observer.spans) != 0 {
		t.Fatal("nil observer must emit nothing")
	}
}

func TestRateLimitedSetObserver(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	observer := &plainObserver{}
	c, err := NewRateLimited(100, 10)
	if err != nil {
		t.Fatal(err)
	}
	c.SetLogger("erroronly")
	c.SetObserver(observer)
	if res := c.Get(context.Background(), server.URL, nil, nil); res.Error != nil {
		t.Fatal(res.Error)
	}
	if len(observer.spans) != 1 {
		t.Fatal("rate limited client did not observe")
	}
}
