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

type extractingObserver struct {
	recordingObserver
	gotTraceparent string
	gotTracestate  string
}

func (o *extractingObserver) Extract(ctx context.Context, header http.Header) context.Context {
	o.extracted = true
	o.gotTraceparent = header.Get("Traceparent")
	o.gotTracestate = header.Get("Tracestate")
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
	if obs.extracted || len(obs.spans) != 1 {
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

func TestTrustedTraceSources(t *testing.T) {
	const sampled = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	cases := []struct {
		name    string
		options *Options
		remote  string
		xff     string
		trusted bool
	}{
		// Default (nil): internal sources trusted, public dropped.
		{"public dropped", nil, "203.0.113.7:1234", "", false},
		{"private trusted", nil, "10.0.0.5:1234", "", true},
		{"rfc1918 172 trusted", nil, "172.16.0.5:1234", "", true},
		{"rfc1918 192 trusted", nil, "192.168.1.5:1234", "", true},
		{"loopback trusted", nil, "127.0.0.1:1234", "", true},
		{"ipv6 ula trusted", nil, "[fd00::5]:1234", "", true},
		{"ipv6 loopback trusted", nil, "[::1]:1234", "", true},
		{"ipv6 public dropped", nil, "[2001:db8::5]:1234", "", false},
		{"link-local dropped", nil, "169.254.1.5:1234", "", false},
		{"ipv6 link-local dropped", nil, "[fe80::5]:1234", "", false},
		{"unparseable dropped", nil, "not-an-addr", "", false},
		// Spoofed XFF from a direct public caller is never read.
		{"spoofed xff dropped", nil, "203.0.113.7:1234", "10.0.0.5", false},
		// Proxied: declared proxy, the XFF client is the source.
		{"proxy public client dropped", &Options{TrustedProxies: []string{"10.0.0.0/8"}},
			"10.0.0.2:1234", "203.0.113.7", false},
		{"proxy private client trusted", &Options{TrustedProxies: []string{"10.0.0.0/8"}},
			"10.0.0.2:1234", "192.168.1.5", true},
		// Client inside the declared proxy range is another proxy hop:
		// unresolved, fail-closed. Declare the proxy range narrowly.
		{"proxy client in proxy range dropped", &Options{TrustedProxies: []string{"10.0.0.0/8"}},
			"10.0.0.2:1234", "10.0.0.5", false},
		{"proxy no xff dropped", &Options{TrustedProxies: []string{"10.0.0.0/8"}},
			"10.0.0.2:1234", "", false},
		// Undeclared proxy: its own (private) address governs.
		{"undeclared proxy governs", nil, "10.0.0.2:1234", "203.0.113.7", true},
		// Overrides.
		{"empty drops everyone", &Options{TrustedTraceSources: []string{}},
			"10.0.0.5:1234", "", false},
		{"custom match", &Options{TrustedTraceSources: []string{"203.0.113.0/24"}},
			"203.0.113.7:1234", "", true},
		{"custom mismatch drops private", &Options{TrustedTraceSources: []string{"203.0.113.0/24"}},
			"10.0.0.5:1234", "", false},
		{"custom single ip", &Options{TrustedTraceSources: []string{"203.0.113.7"}},
			"203.0.113.7:1234", "", true},
		{"trust all v4", &Options{TrustedTraceSources: []string{"0.0.0.0/0", "::/0"}},
			"203.0.113.7:1234", "", true},
		{"trust all v6", &Options{TrustedTraceSources: []string{"0.0.0.0/0", "::/0"}},
			"[2001:db8::5]:1234", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rtr, err := NewWithOptions(tc.options)
			if err != nil {
				t.Fatal(err)
			}
			rtr.SetLogRequest(false)
			obs := &extractingObserver{}
			rtr.SetObserver(obs)
			rtr.Get("/users/{id}", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusCreated)
			})
			req := httptest.NewRequest("GET", "/users/1", nil)
			req.RemoteAddr = tc.remote
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}
			req.Header.Set("Traceparent", sampled)
			req.Header.Set("Tracestate", "vendor=value")
			rec := httptest.NewRecorder()
			rtr.Engine.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("code %d", rec.Code)
			}
			if obs.extracted != tc.trusted {
				t.Fatalf("extracted=%v, want trusted=%v", obs.extracted, tc.trusted)
			}
			if tc.trusted && (obs.gotTraceparent != sampled || obs.gotTracestate != "vendor=value") {
				t.Fatalf("traceparent=%q tracestate=%q", obs.gotTraceparent, obs.gotTracestate)
			}
			if len(obs.spans) != 1 || len(obs.histograms) != 1 || !obs.spans[0].ended {
				t.Fatalf("spans=%d histograms=%d", len(obs.spans), len(obs.histograms))
			}
		})
	}

	// Invalid entries are constructor errors, not panics.
	for _, bad := range []string{"not-an-ip", "10.0.0.0/33", ""} {
		if _, err := NewWithOptions(&Options{TrustedTraceSources: []string{bad}}); err == nil {
			t.Fatalf("TrustedTraceSources %q: expected error", bad)
		}
	}

	// No observer and a non-Extract observer: unchanged either way.
	rtr, err := NewWithOptions(&Options{TrustedTraceSources: []string{"0.0.0.0/0"}})
	if err != nil {
		t.Fatal(err)
	}
	rtr.SetLogRequest(false)
	rtr.Get("/users/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	serveTraced := func() {
		req := httptest.NewRequest("GET", "/users/1", nil)
		req.RemoteAddr = "203.0.113.7:1234"
		req.Header.Set("Traceparent", sampled)
		rec := httptest.NewRecorder()
		rtr.Engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("code %d", rec.Code)
		}
	}
	serveTraced() // nil observer
	plain := &recordingObserver{}
	rtr.SetObserver(plain)
	serveTraced()
	if len(plain.spans) != 1 {
		t.Fatalf("plain spans=%d", len(plain.spans))
	}
}

func TestRoutePatternWithoutChiContext(t *testing.T) {
	if got := routePattern(httptest.NewRequest("GET", "/x", nil)); got != "" {
		t.Fatalf("routePattern %q", got)
	}
}
