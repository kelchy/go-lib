package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kelchy/go-lib/common"
)

// Check every formatting verb and every reachable error, not just Error().
func assertSafeError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("missing diagnostic error")
	}
	for _, verb := range []string{"%s", "%v", "%+v", "%#v"} {
		text := fmt.Sprintf(verb, err)
		for _, private := range []string{"/private-path", "query-value", "fragment-value", "password-value", "user-value", "%zz", "bad-port", "http://", "ftp://"} {
			if strings.Contains(text, private) {
				t.Errorf("diagnostic %s leaks %q: %s", verb, private, text)
			}
		}
	}
	if _, ok := err.(*url.Error); ok {
		t.Error("diagnostic retains url.Error")
	}
	if next := errors.Unwrap(err); next != nil {
		assertSafeError(t, next)
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, next := range joined.Unwrap() {
			assertSafeError(t, next)
		}
	}
}

func captureRequestLog(t *testing.T, request func() Res) (Res, string) {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	previous := os.Stderr
	os.Stderr = file
	defer func() { os.Stderr = previous }()
	res := request()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(data)
}

func TestRequestErrorPrivacy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Case") {
		case "timeout":
			<-r.Context().Done()
		case "invalid location":
			w.Header().Set("Location", "http://example.com/private-path%zz?key=query-value")
			w.WriteHeader(http.StatusFound)
		case "unsupported scheme":
			w.Header().Set("Location", "ftp://example.com/private-path?key=query-value")
			w.WriteHeader(http.StatusFound)
		default:
			w.Header().Set("Location", "/private-path?key=query-value")
			w.WriteHeader(http.StatusFound)
		}
	}))
	defer server.Close()
	refused := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	refused.Close()
	for _, name := range []string{"canceled", "timeout", "refused", "path escape", "host escape", "port", "userinfo", "invalid location", "unsupported scheme", "redirect chain", "check redirect"} {
		t.Run(name, func(t *testing.T) {
			c, err := New()
			if err != nil {
				t.Fatal(err)
			}
			defer c.Client.CloseIdleConnections()
			c.SetLogger("standard")
			observer := &plainObserver{}
			c.SetObserver(observer)
			target := server.URL + "/private-path?key=query-value#fragment-value"
			ctx := context.Background()
			var cancel context.CancelFunc
			switch name {
			case "canceled":
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "timeout":
				c.SetTimeout(20)
				ctx = nil
			case "refused":
				target = refused.URL + "/private-path?key=query-value#fragment-value"
			case "path escape":
				target = "http://example.com/private-path%zz?key=query-value"
			case "host escape":
				target = "http://host%zz/private-path?key=query-value"
			case "port":
				target = "http://example.com:bad-port/private-path?key=query-value"
			case "userinfo":
				target = "http://user-value:password-value@example.com/private-path%zz?key=query-value"
			case "check redirect":
				c.Client.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
					return errors.New("redirect rejected: " + req.URL.String())
				}
			}
			res, output := captureRequestLog(t, func() Res { return c.Get(ctx, target, nil, map[string]string{"X-Case": name}) })
			var original *url.Error
			if !errors.As(res.Error, &original) {
				t.Fatalf("caller error %T: %v", res.Error, res.Error)
			}
			t.Logf("original=%v; inner=%T: %v", original, original.Err, original.Err)
			if name == "canceled" && !errors.Is(res.Error, context.Canceled) {
				t.Fatal("lost cancellation")
			}
			if name == "timeout" && !errors.Is(res.Error, context.DeadlineExceeded) {
				var timeout net.Error
				if !errors.As(res.Error, &timeout) || !timeout.Timeout() {
					t.Fatal("lost timeout")
				}
			}
			if name == "refused" && !errors.Is(res.Error, syscall.ECONNREFUSED) {
				t.Fatal("lost connection refused cause")
			}
			// Compare with the exact pre-fix entry point, including text and unwrap.
			baselineCtx := ctx
			if baselineCtx == nil {
				var done context.CancelFunc
				baselineCtx, done = context.WithTimeout(context.Background(), 20*time.Millisecond)
				defer done()
			}
			req, baseline := http.NewRequestWithContext(baselineCtx, "GET", target, nil)
			if baseline == nil {
				req.Header.Set("X-Case", name)
				_, baseline = c.Client.Do(req)
			}
			if reflect.TypeOf(res.Error) != reflect.TypeOf(baseline) || res.Error.Error() != baseline.Error() || reflect.TypeOf(errors.Unwrap(res.Error)) != reflect.TypeOf(errors.Unwrap(baseline)) || errors.Unwrap(res.Error).Error() != errors.Unwrap(baseline).Error() {
				t.Fatalf("caller error changed: %v / %v", res.Error, baseline)
			}
			if len(observer.spans) != 1 || len(observer.histograms) != 1 {
				t.Fatal("missing telemetry")
			}
			span := observer.spans[0]
			assertSafeError(t, span.err)
			if span.status != common.SpanStatusFailure || span.attrs["error.type"] != "transport" || !span.ended {
				t.Fatalf("changed span: %+v", span)
			}
			var line struct{ Scope, Msg string }
			if err := json.Unmarshal([]byte(output), &line); err != nil {
				t.Fatalf("log: %v: %s", err, output)
			}
			scope := "HTTPC_DO"
			if strings.Contains(name, "escape") || name == "port" || name == "userinfo" {
				scope = "HTTPC_NEW"
			}
			if line.Scope != scope || line.Msg != span.err.Error() {
				t.Fatalf("log and observer differ: %+v / %v", line, span.err)
			}
			assertSafeError(t, errors.New(output))
			t.Logf("safe=%s", span.err)
		})
	}
}

func TestDiagnosticErrorCauses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		want     string
		sentinel error
	}{
		{"canceled", context.Canceled, "context canceled", context.Canceled},
		{"deadline", context.DeadlineExceeded, "context deadline exceeded", context.DeadlineExceeded},
		{"timeout", &net.DNSError{IsTimeout: true, Name: "query-value", Err: "password-value"}, "http/client: request timed out", nil},
		{"refused", &net.OpError{Op: "query-value", Err: syscall.ECONNREFUSED}, "http/client: " + syscall.ECONNREFUSED.Error(), nil},
		{"errno", syscall.EACCES, "http/client: " + syscall.EACCES.Error(), nil},
		{"dns", &net.DNSError{Name: "query-value", Err: "password-value"}, "http/client: DNS lookup failed", nil},
		{"certificate", &tls.CertificateVerificationError{Err: errors.New("password-value")}, "http/client: TLS certificate verification failed", nil},
		{"record", tls.RecordHeaderError{Msg: "password-value"}, "http/client: invalid TLS record", nil},
		{"escape", url.EscapeError("%zz"), "http/client: invalid URL escape", nil},
		{"host", url.InvalidHostError("password-value"), "http/client: invalid URL host", nil},
		{"eof", io.EOF, "EOF", io.EOF},
		{"unexpected eof", io.ErrUnexpectedEOF, "unexpected EOF", io.ErrUnexpectedEOF},
		{"unknown", errors.New("http://user-value:password-value@example.com/private-path?key=query-value#fragment-value"), "http/client: request failed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := &url.Error{Op: "Get", URL: "http://example.com/private-path?key=query-value", Err: fmt.Errorf("password-value: %w", tc.err)}
			safe := diagnosticError(original)
			assertSafeError(t, safe)
			if safe.Error() != tc.want {
				t.Fatalf("got %q, want %q", safe, tc.want)
			}
			if tc.sentinel != nil && !errors.Is(safe, tc.sentinel) {
				t.Fatal("lost safe sentinel")
			}
			if errors.Unwrap(safe) != nil {
				t.Fatal("diagnostic must not retain a chain")
			}
		})
	}
}

func TestRateLimitedErrorPrivacy(t *testing.T) {
	for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			c, err := NewRateLimited(100, 10)
			if err != nil {
				t.Fatal(err)
			}
			c.SetLogger("standard")
			observer := &plainObserver{}
			c.SetObserver(observer)
			request := map[string]func(context.Context, string, []byte, map[string]string) Res{
				"GET": c.Get, "POST": c.Post, "PUT": c.Put, "PATCH": c.Patch, "DELETE": c.Delete,
			}[method]
			target := "http://user-value:password-value@example.com/private-path%zz?key=query-value"
			res, output := captureRequestLog(t, func() Res { return request(context.Background(), target, nil, nil) })
			if res.Error == nil || len(observer.spans) != 1 || output == "" {
				t.Fatal("missing request failure")
			}
			assertSafeError(t, observer.spans[0].err)
			var line struct{ Msg string }
			if err := json.Unmarshal([]byte(output), &line); err != nil {
				t.Fatal(err)
			}
			assertSafeError(t, errors.New(output))
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			res, output = captureRequestLog(t, func() Res { return request(ctx, target, nil, nil) })
			if !errors.Is(res.Error, context.Canceled) || output != "" || len(observer.spans) != 1 {
				t.Fatal("limiter failure must stay silent")
			}
		})
	}
}
