package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kelchy/go-lib/log"
)

func TestNew(t *testing.T) {
	// Test case with empty origins and headers
	router, err := New(nil, nil)
	if err != nil {
		t.Fatalf("Error creating router: %v", err)
	}
	if router == nil {
		t.Fatal("Router is nil")
	}

	// Test case with invalid log configuration
	_, err = log.New("invalid config")
	if err == nil {
		t.Fatal("Expected an error creating logger")
	}

	// happy flow
	origins := []string{"http://localhost"}
	headers := []string{"Accept", "Content-Type"}

	router, err = New(origins, headers)
	if err != nil {
		t.Fatalf("Error creating router: %v", err)
	}

	if router == nil {
		t.Fatal("Router is nil")
	}

	// Test that the router has the expected fields
	if router.log == (log.Log{}) {
		t.Fatal("Log is nil/invalid")
	}
	if router.logRequest != true {
		t.Fatal("LogRequest should be true by default")
	}
	if len(router.logSkipPath) != 1 || router.logSkipPath[0] != "/" {
		t.Fatal("LogSkipPath should have the default value")
	}
	if router.Engine == nil {
		t.Fatal("Engine is nil")
	}

	// Test that the router middleware has been set correctly
	req, err := http.NewRequest("GET", "/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp := httptest.NewRecorder()
	router.Engine.ServeHTTP(resp, req)
	if resp.Code != http.StatusNotFound {
		t.Fatal("catchall middleware should return 404")
	}

	// Test case with empty origins and default headers
	router, err = New(nil, []string{})
	if err != nil {
		t.Fatalf("Error creating router: %v", err)
	}
	if router == nil {
		t.Fatal("Router is nil")
	}

	// Test case with default origins and empty headers
	router, err = New([]string{}, nil)
	if err != nil {
		t.Fatalf("Error creating router: %v", err)
	}
	if router == nil {
		t.Fatal("Router is nil")
	}
}

func TestNewWithCorsOptions(t *testing.T) {
	// Test case with empty origins and headers and nil AllowedOriginFunc
	corsOptions := &CorsOptions{
		Origins:           nil,
		Headers:           nil,
		AllowedOriginFunc: nil,
	}
	router, err := NewWithCorsOptions(corsOptions)
	if err != nil {
		t.Fatalf("Error creating router: %v", err)
	}
	if router == nil {
		t.Fatal("Router is nil")
	}
	// Test case with empty origins and headers and nil AllowedOriginFunc
	corsOptions = &CorsOptions{
		Origins:           []string{},
		Headers:           []string{},
		AllowedOriginFunc: nil,
	}
	router, err = NewWithCorsOptions(corsOptions)
	if err != nil {
		t.Fatalf("Error creating router: %v", err)
	}
	if router == nil {
		t.Fatal("Router is nil")
	}
	// Test case with empty origins and headers and AllowedOriginFunc
	corsOptions = &CorsOptions{
		Origins:           []string{},
		Headers:           []string{},
		AllowedOriginFunc: func(r *http.Request, origin string) bool { return true },
	}
	router, err = NewWithCorsOptions(corsOptions)
	if err != nil {
		t.Fatalf("Error creating router: %v", err)
	}
	if router == nil {
		t.Fatal("Router is nil")
	}
	// Test case with all values present
	corsOptions = &CorsOptions{
		Origins:           []string{"http://localhost"},
		Headers:           []string{"Accept", "Content-Type"},
		AllowedOriginFunc: func(r *http.Request, origin string) bool { return true },
	}
	router, err = NewWithCorsOptions(corsOptions)
	if err != nil {
		t.Fatalf("Error creating router: %v", err)
	}
	if router == nil {
		t.Fatal("Router is nil")
	}
}

func TestClientIPRemoteAddrOnly(t *testing.T) {
	router, err := New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var gotIP, gotRemote string
	router.Get("/ip", func(w http.ResponseWriter, r *http.Request) {
		gotIP = ClientIP(r)
		gotRemote = r.RemoteAddr
	})
	req := httptest.NewRequest("GET", "/ip", nil)
	req.RemoteAddr = "203.0.113.7:1234"
	// Spoofed forwarded headers must be ignored.
	req.Header.Set("X-Forwarded-For", "198.51.100.9")
	req.Header.Set("X-Real-IP", "198.51.100.10")
	req.Header.Set("True-Client-IP", "198.51.100.11")
	router.Engine.ServeHTTP(httptest.NewRecorder(), req)
	if gotIP != "203.0.113.7" {
		t.Fatalf("ClientIP = %q, want RemoteAddr IP 203.0.113.7", gotIP)
	}
	if gotRemote != "203.0.113.7:1234" {
		t.Fatalf("RemoteAddr mutated to %q", gotRemote)
	}

	// Unparseable RemoteAddr: no client IP.
	req = httptest.NewRequest("GET", "/ip", nil)
	req.RemoteAddr = "not-an-addr"
	router.Engine.ServeHTTP(httptest.NewRecorder(), req)
	if gotIP != "" {
		t.Fatalf("ClientIP = %q, want empty for unparseable RemoteAddr", gotIP)
	}
}

func TestClientIPTrustedProxies(t *testing.T) {
	router, err := NewWithOptions(&Options{TrustedProxies: []string{"10.0.0.0/8", "127.0.0.1", "::1"}})
	if err != nil {
		t.Fatal(err)
	}
	var gotIP, gotRemote string
	router.Get("/ip", func(w http.ResponseWriter, r *http.Request) {
		gotIP = ClientIP(r)
		gotRemote = r.RemoteAddr
	})
	serve := func(remote, xff string) {
		req := httptest.NewRequest("GET", "/ip", nil)
		req.RemoteAddr = remote
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		router.Engine.ServeHTTP(httptest.NewRecorder(), req)
	}

	// Trusted peer: XFF read, trusted hops skipped.
	serve("10.0.0.2:1234", "198.51.100.9, 10.0.0.1")
	if gotIP != "198.51.100.9" {
		t.Fatalf("trusted peer: ClientIP = %q, want 198.51.100.9", gotIP)
	}
	if gotRemote != "10.0.0.2:1234" {
		t.Fatalf("RemoteAddr mutated to %q", gotRemote)
	}
	// Single-IP trusted proxy.
	serve("127.0.0.1:1234", "198.51.100.9")
	if gotIP != "198.51.100.9" {
		t.Fatalf("single-IP proxy: ClientIP = %q, want 198.51.100.9", gotIP)
	}
	// Untrusted peer reaching the server directly: XFF ignored.
	serve("203.0.113.7:1234", "198.51.100.9")
	if gotIP != "203.0.113.7" {
		t.Fatalf("untrusted peer: ClientIP = %q, want peer 203.0.113.7", gotIP)
	}
	// Trusted peer without XFF: fail-closed, no client IP.
	serve("10.0.0.2:1234", "")
	if gotIP != "" {
		t.Fatalf("trusted peer no XFF: ClientIP = %q, want empty", gotIP)
	}

	// Invalid trusted proxy entries are errors, not panics.
	for _, bad := range []string{"not-an-ip", "10.0.0.0/33", ""} {
		if _, err := NewWithOptions(&Options{TrustedProxies: []string{bad}}); err == nil {
			t.Fatalf("TrustedProxies %q: expected error", bad)
		}
	}
	// Nil options and nil Cors use the defaults.
	if _, err := NewWithOptions(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWithOptions(&Options{}); err != nil {
		t.Fatal(err)
	}
}

func TestJSONAndURLParam(t *testing.T) {
	router, err := New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	router.Get("/hello/{name}", func(w http.ResponseWriter, r *http.Request) {
		JSON(w, r, map[string]string{"name": URLParam(r, "name")})
	})
	resp := httptest.NewRecorder()
	router.Engine.ServeHTTP(resp, httptest.NewRequest("GET", "/hello/world", nil))
	if resp.Code != http.StatusOK || resp.Body.String() != "{\"name\":\"world\"}\n" {
		t.Fatalf("got %d %q", resp.Code, resp.Body.String())
	}
}
