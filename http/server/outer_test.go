package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kelchy/go-lib/common"
)

type outerContextKey struct{}

type outerObserver struct {
	common.NoopObserver
	start     func(context.Context)
	histogram func(context.Context)
	extract   func(context.Context, http.Header) context.Context
}

func (o outerObserver) Start(ctx context.Context, _ string, _ ...common.Attr) (context.Context, common.Span) {
	if o.start != nil {
		o.start(ctx)
	}
	return ctx, common.NoopSpan{}
}
func (o outerObserver) Histogram(ctx context.Context, _ string, _ float64, _ ...common.Attr) {
	if o.histogram != nil {
		o.histogram(ctx)
	}
}
func (o outerObserver) Extract(ctx context.Context, h http.Header) context.Context {
	if o.extract != nil {
		return o.extract(ctx, h)
	}
	return ctx
}

func TestOuterMiddlewareRequests(t *testing.T) {
	for _, tc := range []struct {
		name, method, path string
		status             int
		observed           bool
	}{
		{"normal", "GET", "/ok", 204, true},
		{"preflight", "OPTIONS", "/ok", 200, false},
		{"not found", "GET", "/missing", 404, true},
		{"method not allowed", "POST", "/ok", 405, true},
		{"handler panic", "GET", "/panic", 500, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []string
			var starts, histograms int
			outer := func(name string) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						events = append(events, name)
						if got := ClientIP(r); got != "" {
							t.Errorf("outer ClientIP=%q", got)
						}
						if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
							t.Errorf("CORS ran before outer: %q", got)
						}
						if starts != 0 {
							t.Error("observer ran before outer")
						}
						w.Header().Add("X-Outer", name)
						next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), outerContextKey{}, "prepared")))
						events = append(events, name+" after")
					})
				}
			}
			rtr, err := NewWithOptions(&Options{OuterMiddlewares: []func(http.Handler) http.Handler{outer("first"), outer("second")}, Cors: &CorsOptions{
				AllowedOriginFunc: func(_ *http.Request, _ string) bool { events = append(events, "cors"); return true },
			}})
			if err != nil {
				t.Fatal(err)
			}
			rtr.SetLogRequest(false)
			rtr.SetObserver(outerObserver{start: func(ctx context.Context) {
				starts++
				events = append(events, "start")
				if ctx.Value(outerContextKey{}) != "prepared" {
					t.Error("Start lost outer context")
				}
			}, histogram: func(ctx context.Context) {
				histograms++
				events = append(events, "histogram")
				if ctx.Value(outerContextKey{}) != "prepared" {
					t.Error("Histogram lost outer context")
				}
			}})
			rtr.Engine.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if ClientIP(r) != "192.0.2.1" {
						t.Errorf("inner ClientIP=%q", ClientIP(r))
					}
					if starts != 1 {
						t.Error("Use ran before observer")
					}
					events = append(events, "use")
					next.ServeHTTP(w, r)
				})
			})
			rtr.Get("/ok", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
			rtr.Get("/panic", func(http.ResponseWriter, *http.Request) { panic("handler panic") })
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.RemoteAddr = "192.0.2.1:1234"
			req.Header.Set("Origin", "https://example.com")
			if tc.method == "OPTIONS" {
				req.Header.Set("Access-Control-Request-Method", "GET")
			}
			rec := httptest.NewRecorder()
			rtr.Engine.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d want=%d", rec.Code, tc.status)
			}
			if got := rec.Result().Header.Values("X-Outer"); !reflect.DeepEqual(got, []string{"first", "second"}) {
				t.Errorf("outer headers=%v", got)
			}
			if rec.Header().Get("Access-Control-Allow-Origin") != "https://example.com" {
				t.Error("missing CORS header")
			}
			want := []string{"first", "second", "cors"}
			if tc.observed {
				want = append(want, "start", "use", "histogram")
			}
			want = append(want, "second after", "first after")
			if !reflect.DeepEqual(events, want) {
				t.Errorf("events=%v want=%v", events, want)
			}
			count := 0
			if tc.observed {
				count = 1
			}
			if starts != count || histograms != count {
				t.Errorf("starts=%d histograms=%d", starts, histograms)
			}
		})
	}
}

func TestOuterMiddlewareNilEntries(t *testing.T) {
	installed := false
	valid := func(next http.Handler) http.Handler { installed = true; return next }
	for _, tc := range []struct {
		entries []func(http.Handler) http.Handler
		index   int
	}{
		{[]func(http.Handler) http.Handler{nil}, 0},
		{[]func(http.Handler) http.Handler{valid, nil}, 1},
	} {
		rtr, err := NewWithOptions(&Options{OuterMiddlewares: tc.entries})
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("OuterMiddlewares[%d]", tc.index)) {
			t.Fatalf("error=%v", err)
		}
		if installed || rtr.Engine != nil {
			t.Fatal("middleware installed before validation")
		}
	}
}

func TestOuterMiddlewareDefaults(t *testing.T) {
	for _, method := range []string{"GET", "OPTIONS", "POST"} {
		var baseline *httptest.ResponseRecorder
		for _, opts := range []*Options{nil, {}, {OuterMiddlewares: []func(http.Handler) http.Handler{}}} {
			rtr, err := NewWithOptions(opts)
			if err != nil {
				t.Fatal(err)
			}
			rtr.SetLogRequest(false)
			obs := &recordingObserver{}
			rtr.SetObserver(obs)
			rtr.Get("/ok", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Client-IP", ClientIP(r))
				w.WriteHeader(204)
			})
			req := httptest.NewRequest(method, "/ok", nil)
			req.Header.Set("Origin", "http://localhost")
			req.Header.Set("Access-Control-Request-Method", "GET")
			rec := httptest.NewRecorder()
			rtr.Engine.ServeHTTP(rec, req)
			if baseline == nil {
				baseline = rec
			} else if rec.Code != baseline.Code || !reflect.DeepEqual(rec.Header(), baseline.Header()) || rec.Body.String() != baseline.Body.String() {
				t.Fatalf("default changed: %v vs %v", rec, baseline)
			}
			want := 1
			if method == "OPTIONS" {
				want = 0
			}
			if len(obs.spans) != want || len(obs.histograms) != want {
				t.Fatal("default observation changed")
			}
		}
	}
}

func TestOuterMiddlewareShortCircuitAndPanic(t *testing.T) {
	for _, panics := range []bool{false, true} {
		t.Run(fmt.Sprint(panics), func(t *testing.T) {
			obs := &recordingObserver{}
			rtr, err := NewWithOptions(&Options{OuterMiddlewares: []func(http.Handler) http.Handler{func(http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if panics {
						panic("outer panic")
					}
					w.WriteHeader(202)
				})
			}}})
			if err != nil {
				t.Fatal(err)
			}
			rtr.SetObserver(obs)
			rtr.Engine.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("Use reached") })
			})
			rtr.Get("/ok", func(http.ResponseWriter, *http.Request) { t.Error("handler reached") })
			req := httptest.NewRequest("GET", "/ok", nil)
			req.Header.Set("Origin", "http://localhost")
			rec := httptest.NewRecorder()
			output, err := os.CreateTemp(t.TempDir(), "logs")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = output.Close() }()
			var recovered any
			func() {
				stdout, stderr := os.Stdout, os.Stderr
				os.Stdout, os.Stderr = output, output
				defer func() { os.Stdout, os.Stderr = stdout, stderr }()
				defer func() { recovered = recover() }()
				rtr.Engine.ServeHTTP(rec, req)
			}()
			logs, err := os.ReadFile(output.Name())
			if err != nil {
				t.Fatal(err)
			}
			if len(logs) != 0 {
				t.Errorf("unexpected package log: %s", logs)
			}
			if panics {
				if recovered != "outer panic" {
					t.Fatalf("panic=%v", recovered)
				}
			} else if recovered != nil || rec.Code != 202 {
				t.Fatalf("panic=%v status=%d", recovered, rec.Code)
			}
			if rec.Header().Get("Access-Control-Allow-Origin") != "" || len(obs.spans) != 0 || len(obs.histograms) != 0 {
				t.Fatal("built-ins ran")
			}
		})
	}
}

func TestOuterMiddlewareRunContext(t *testing.T) {
	for _, proto := range []string{"http", "h2c"} {
		t.Run(proto, func(t *testing.T) {
			rtr, err := NewWithOptions(&Options{OuterMiddlewares: []func(http.Handler) http.Handler{func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("X-Outer", "present")
					next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), outerContextKey{}, "network")))
				})
			}}})
			if err != nil {
				t.Fatal(err)
			}
			rtr.SetLogRequest(false)
			observations := make(chan string, 2)
			rtr.SetObserver(outerObserver{start: func(ctx context.Context) { observations <- fmt.Sprint(ctx.Value(outerContextKey{})) }, histogram: func(ctx context.Context) { observations <- fmt.Sprint(ctx.Value(outerContextKey{})) }})
			rtr.Get("/ok", func(w http.ResponseWriter, r *http.Request) {
				if r.Context().Value(outerContextKey{}) != "network" {
					t.Error("handler lost context")
				}
				w.WriteHeader(204)
			})
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			old := listen
			listen = func(string, string) (net.Listener, error) { return ln, nil }
			defer func() { listen = old }()
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- rtr.RunContext(ctx, proto, ln.Addr().String()) }()
			defer func() {
				cancel()
				if err := await302(t, done); err != nil {
					t.Error(err)
				}
			}()
			protocols := new(http.Protocols)
			protocols.SetHTTP1(proto == "http")
			protocols.SetUnencryptedHTTP2(proto == "h2c")
			tr := &http.Transport{Protocols: protocols}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: 2 * time.Second}
			res, err := client.Get("http://" + ln.Addr().String() + "/ok")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Body.Close() }()
			wantProto := 1
			if proto == "h2c" {
				wantProto = 2
			}
			if res.StatusCode != 204 || res.Header.Get("X-Outer") != "present" || res.ProtoMajor != wantProto {
				t.Fatalf("response=%v", res)
			}
			for range 2 {
				if got := await302(t, observations); got != "network" {
					t.Errorf("observer context=%q", got)
				}
			}
		})
	}
}

// Extraction is observer-defined: a trusted incoming header may replace the
// parent prepared outside, while a dropped header leaves that context intact.
func TestOuterMiddlewareTraceExtraction(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		t.Run(fmt.Sprint(trusted), func(t *testing.T) {
			extracted := false
			rtr, err := NewWithOptions(&Options{
				TrustedTraceSources: []string{"10.0.0.0/8"},
				OuterMiddlewares: []func(http.Handler) http.Handler{func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), outerContextKey{}, "outer parent")))
					})
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			rtr.SetLogRequest(false)
			rtr.SetObserver(outerObserver{
				extract: func(ctx context.Context, h http.Header) context.Context {
					extracted = true
					if ctx.Value(outerContextKey{}) != "outer parent" {
						t.Error("extraction lost outer context")
					}
					return context.WithValue(ctx, outerContextKey{}, h.Get("Traceparent"))
				},
				start: func(ctx context.Context) {
					want := "outer parent"
					if trusted {
						want = "incoming parent"
					}
					if got := ctx.Value(outerContextKey{}); got != want {
						t.Errorf("Start parent=%v want=%s", got, want)
					}
				},
			})
			rtr.Get("/ok", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
			req := httptest.NewRequest("GET", "/ok", nil)
			req.RemoteAddr = "203.0.113.1:1234"
			if trusted {
				req.RemoteAddr = "10.0.0.1:1234"
			}
			req.Header.Set("Traceparent", "incoming parent")
			rtr.Engine.ServeHTTP(httptest.NewRecorder(), req)
			if extracted != trusted {
				t.Errorf("extracted=%v", extracted)
			}
		})
	}
}

func TestOuterMiddlewareAddressChanges(t *testing.T) {
	for _, forwarded := range []bool{false, true} {
		t.Run(fmt.Sprint(forwarded), func(t *testing.T) {
			obs := &extractingObserver{}
			rtr, err := NewWithOptions(&Options{
				TrustedProxies: []string{"127.0.0.1"},
				OuterMiddlewares: []func(http.Handler) http.Handler{func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if ClientIP(r) != "" {
							t.Error("client IP already resolved")
						}
						if forwarded {
							r.Header.Set("X-Forwarded-For", "10.0.0.1")
						} else {
							r.RemoteAddr = "10.0.0.1:1234"
						}
						next.ServeHTTP(w, r)
					})
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			rtr.SetLogRequest(false)
			rtr.SetObserver(obs)
			rtr.Get("/ok", func(w http.ResponseWriter, r *http.Request) {
				if ClientIP(r) != "10.0.0.1" {
					t.Errorf("client IP=%q", ClientIP(r))
				}
				w.WriteHeader(204)
			})
			req := httptest.NewRequest("GET", "/ok", nil)
			req.RemoteAddr = "203.0.113.1:1234"
			if forwarded {
				req.RemoteAddr = "127.0.0.1:1234"
				req.Header.Set("X-Forwarded-For", "203.0.113.1")
			}
			rtr.Engine.ServeHTTP(httptest.NewRecorder(), req)
			if !obs.extracted {
				t.Error("trace-source trust did not use changed address")
			}
		})
	}
}
