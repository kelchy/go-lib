package server

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kelchy/go-lib/common"
)

type recordedSpan struct {
	name   string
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

type recordingObserver struct {
	spans      []*recordedSpan
	histograms []string
	histAttrs  map[string]interface{}
	extracted  bool
}

func (o *recordingObserver) Start(ctx context.Context, name string, attrs ...common.Attr) (context.Context, common.Span) {
	s := &recordedSpan{name: name, attrs: map[string]interface{}{}}
	s.SetAttributes(attrs...)
	o.spans = append(o.spans, s)
	return ctx, s
}
func (o *recordingObserver) Histogram(_ context.Context, name string, _ float64, attrs ...common.Attr) {
	o.histograms = append(o.histograms, name)
	o.histAttrs = map[string]interface{}{}
	for _, a := range attrs {
		o.histAttrs[a.Key] = a.Value
	}
}

type extractingObserver struct{ recordingObserver }

func (o *extractingObserver) Extract(ctx context.Context, _ http.Header) context.Context {
	o.extracted = true
	return ctx
}

func observedRouter(t *testing.T, obs common.Observer) *Router {
	t.Helper()
	rtr, err := New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rtr.SetLogRequest(false)
	rtr.SetObserver(obs)
	rtr.Get("/users/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) })
	rtr.Get("/empty", func(http.ResponseWriter, *http.Request) {})
	rtr.Get("/fail", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	rtr.Get("/panic", func(http.ResponseWriter, *http.Request) { panic(errors.New("boom")) })
	rtr.Get("/panic-string", func(http.ResponseWriter, *http.Request) { panic("bang") })
	return rtr
}

func serve(rtr *Router, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	rtr.Engine.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestObserverSuccess(t *testing.T) {
	obs := &extractingObserver{}
	rtr := observedRouter(t, obs)
	if rec := serve(rtr, "GET", "/users/42?secret=1"); rec.Code != http.StatusCreated {
		t.Fatalf("code %d", rec.Code)
	}
	if !obs.extracted || len(obs.spans) != 1 {
		t.Fatalf("extracted=%v spans=%d", obs.extracted, len(obs.spans))
	}
	s := obs.spans[0]
	if s.name != "GET" || s.attrs["http.route"] != "/users/{id}" ||
		s.attrs["http.response.status_code"] != http.StatusCreated ||
		s.attrs[common.SpanKindAttr] != "server" || s.attrs["url.scheme"] != "http" ||
		s.status != common.SpanStatusSuccess || !s.ended {
		t.Fatalf("span %+v", s)
	}
	if len(obs.histograms) != 1 || obs.histograms[0] != "http.server.request.duration" ||
		obs.histAttrs["http.route"] != "/users/{id}" {
		t.Fatalf("histograms %v %v", obs.histograms, obs.histAttrs)
	}
	for k := range s.attrs {
		if k == "url.query" || k == "url.path" {
			t.Fatalf("content attr recorded: %s", k)
		}
	}
}

func TestObserverOutcomes(t *testing.T) {
	obs := &recordingObserver{}
	rtr := observedRouter(t, obs)
	serve(rtr, "GET", "/empty")        // implicit 200
	serve(rtr, "GET", "/fail")         // 502
	serve(rtr, "GET", "/panic")        // panic error
	serve(rtr, "GET", "/panic-string") // panic string
	serve(rtr, "GET", "/missing")      // 404, no route
	serve(rtr, "BREW", "/users/1")     // non-standard method
	serve(rtr, "GET", "/")             // skipped health path
	if len(obs.spans) != 6 {
		t.Fatalf("spans %d", len(obs.spans))
	}
	if obs.spans[0].attrs["http.response.status_code"] != http.StatusOK {
		t.Fatalf("empty status %v", obs.spans[0].attrs)
	}
	if obs.spans[1].status != common.SpanStatusFailure || obs.spans[1].attrs["error.type"] != "500" {
		t.Fatalf("fail span %+v", obs.spans[1])
	}
	if obs.spans[2].err == nil || obs.spans[2].status != common.SpanStatusFailure ||
		obs.spans[2].attrs["http.response.status_code"] != http.StatusInternalServerError {
		t.Fatalf("panic span %+v", obs.spans[2])
	}
	if obs.spans[3].err == nil || obs.spans[3].err.Error() != "bang" {
		t.Fatalf("panic-string span %+v", obs.spans[3])
	}
	if _, ok := obs.spans[4].attrs["http.route"]; ok {
		t.Fatalf("404 route %v", obs.spans[4].attrs)
	}
	if obs.spans[5].name != "_OTHER" {
		t.Fatalf("method span %q", obs.spans[5].name)
	}
}

func TestObserverNilAndTLS(t *testing.T) {
	rtr := observedRouter(t, nil)
	if rec := serve(rtr, "GET", "/users/1"); rec.Code != http.StatusCreated {
		t.Fatalf("nil observer code %d", rec.Code)
	}
	obs := &recordingObserver{}
	rtr.SetObserver(obs)
	req := httptest.NewRequest("GET", "https://example.com/users/1", nil)
	req.TLS = &tls.ConnectionState{}
	rtr.Engine.ServeHTTP(httptest.NewRecorder(), req)
	if obs.spans[0].attrs["url.scheme"] != "https" {
		t.Fatalf("scheme %v", obs.spans[0].attrs)
	}
}

func TestRoutePatternWithoutChiContext(t *testing.T) {
	if got := routePattern(httptest.NewRequest("GET", "/x", nil)); got != "" {
		t.Fatalf("routePattern %q", got)
	}
}
