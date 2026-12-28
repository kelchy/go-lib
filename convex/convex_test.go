package convex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kelchy/go-lib/log"
)

// testServer answers query_ts and records function calls.
type testServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []recordedRequest
	handler  func(w http.ResponseWriter, r *http.Request, body []byte)
	pings    atomic.Int64
}

type recordedRequest struct {
	Path string
	Auth string
	Body map[string]interface{}
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	ts := &testServer{}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/query_ts" {
			ts.pings.Add(1)
			_, _ = w.Write([]byte(`{"ts":"123"}`))
			return
		}
		var decoded map[string]interface{}
		_ = json.Unmarshal(body, &decoded)
		ts.mu.Lock()
		ts.requests = append(ts.requests, recordedRequest{
			Path: r.URL.Path,
			Auth: r.Header.Get("Authorization"),
			Body: decoded,
		})
		handler := ts.handler
		ts.mu.Unlock()
		if handler != nil {
			handler(w, r, body)
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","value":{"ok":true},"logLines":["hello from function"]}`))
	}))
	t.Cleanup(ts.Close)
	return ts
}

func (ts *testServer) lastRequest(t *testing.T) recordedRequest {
	t.Helper()
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.requests) == 0 {
		t.Fatal("no function requests recorded")
	}
	return ts.requests[len(ts.requests)-1]
}

func captureOutput(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	outR, outW, _ := os.Pipe()
	errR, errW, _ := os.Pipe()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, errW
	fn()
	os.Stdout, os.Stderr = oldOut, oldErr
	_ = outW.Close()
	_ = errW.Close()
	out, _ := io.ReadAll(outR)
	errOut, _ := io.ReadAll(errR)
	return string(out), string(errOut)
}

func TestSingleton(t *testing.T) {
	ts := newTestServer(t)
	first, err := New(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewContext(context.Background(), ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("New did not return the singleton")
	}
	if ts.pings.Load() != 1 {
		t.Fatalf("pings = %d, want 1", ts.pings.Load())
	}
	if first.URI != ts.URL {
		t.Fatalf("URI = %q, want %q", first.URI, ts.URL)
	}

	authed, err := NewWithOptions(context.Background(), ts.URL, WithAuth("jwt"))
	if err != nil {
		t.Fatal(err)
	}
	if authed == first {
		t.Fatal("different auth options must not share a singleton")
	}
	authedAgain, err := NewWithOptions(nil, ts.URL, WithAuth("jwt")) //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil {
		t.Fatal(err)
	}
	if authed != authedAgain {
		t.Fatal("same auth options must share a singleton")
	}

	// Concurrent construction returns one client and pings once.
	other := newTestServer(t)
	var wg sync.WaitGroup
	clients := make([]*Client, 8)
	for i := range clients {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			clients[i], _ = New(other.URL)
		}(i)
	}
	wg.Wait()
	for _, client := range clients {
		if client != clients[0] {
			t.Fatal("concurrent New returned different clients")
		}
	}
	if other.pings.Load() != 1 {
		t.Fatalf("concurrent pings = %d, want 1", other.pings.Load())
	}

	if err := first.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Query(context.Background(), "messages:list", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Query after Close error = %v, want ErrClosed", err)
	}
	if err := first.Ready(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Ready after Close error = %v, want ErrClosed", err)
	}
	recreated, err := New(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	if recreated == first {
		t.Fatal("New after Close must create a fresh client")
	}
	_ = recreated.Close(nil)  //nolint:staticcheck // nil ctx is part of the API contract
	_ = authed.Close(nil)     //nolint:staticcheck // nil ctx is part of the API contract
	_ = clients[0].Close(nil) //nolint:staticcheck // nil ctx is part of the API contract
}

func TestNewValidation(t *testing.T) {
	for _, uri := range []string{
		"", "not a uri", "ftp://example.com", "https://",
		"https://user:pass@example.com", "https://example.com?x=1",
		"https://example.com#frag", "://missing-scheme",
	} {
		if _, err := New(uri); err == nil {
			t.Fatalf("New(%q) expected error", uri)
		}
	}
	ts := newTestServer(t)
	if _, err := NewWithOptions(context.Background(), ts.URL, WithTimeout(-time.Second)); err == nil {
		t.Fatal("negative timeout expected error")
	}
	if _, err := NewWithOptions(context.Background(), ts.URL,
		WithAdminAuth("key", map[string]interface{}{"bad": make(chan int)})); err == nil {
		t.Fatal("unmarshalable acting-as identity expected error")
	}
}

func TestNewPingFailureNotCached(t *testing.T) {
	var attempts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("down"))
			return
		}
		_, _ = w.Write([]byte(`{"ts":"1"}`))
	}))
	defer server.Close()
	if _, err := New(server.URL); err == nil {
		t.Fatal("first New expected ping error")
	}
	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("second New error = %v, failed construction must not be cached", err)
	}
	_ = client.Close(nil) //nolint:staticcheck // nil ctx is part of the API contract
}

func TestQueryMutationActionFunction(t *testing.T) {
	ts := newTestServer(t)
	client, err := New(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close(nil) }() //nolint:staticcheck // nil ctx is part of the API contract
	ctx := context.Background()

	stdout, _ := captureOutput(t, func() {
		value, err := client.Query(ctx, "messages:list", Args{"channel": "general", "limit": 10})
		if err != nil {
			t.Fatal(err)
		}
		doc, ok := value.(map[string]interface{})
		if !ok || doc["ok"] != true {
			t.Fatalf("Query value = %#v", value)
		}
	})
	if !strings.Contains(stdout, "CONVEX_QUERY") || !strings.Contains(stdout, "hello from function") {
		t.Fatalf("logLines not emitted through logger: %q", stdout)
	}
	req := ts.lastRequest(t)
	if req.Path != "/api/query" || req.Body["path"] != "messages:list" ||
		req.Body["format"] != "convex_encoded_json" {
		t.Fatalf("query request = %#v", req)
	}
	args, ok := req.Body["args"].([]interface{})
	if !ok || len(args) != 1 {
		t.Fatalf("query args = %#v, want one-element array", req.Body["args"])
	}

	var out struct {
		OK bool `json:"ok"`
	}
	if err := client.QueryInto(nil, "messages:list", nil, &out); err != nil || !out.OK { //nolint:staticcheck // nil ctx is part of the API contract
		t.Fatalf("QueryInto = (%+v, %v)", out, err)
	}
	if err := client.MutationInto(ctx, "messages:send", Args{"body": "hi"}, &out); err != nil || !out.OK {
		t.Fatalf("MutationInto = (%+v, %v)", out, err)
	}
	if got := ts.lastRequest(t).Path; got != "/api/mutation" {
		t.Fatalf("mutation path = %q", got)
	}
	if _, err := client.Mutation(ctx, "messages:send", nil, MutationOptions{SkipQueue: true}); err != nil {
		t.Fatal(err)
	}
	if err := client.ActionInto(ctx, "actions:send", nil, &out); err != nil || !out.OK {
		t.Fatalf("ActionInto = (%+v, %v)", out, err)
	}
	if got := ts.lastRequest(t).Path; got != "/api/action" {
		t.Fatalf("action path = %q", got)
	}
	if _, err := client.Action(ctx, "actions:send", nil); err != nil {
		t.Fatal(err)
	}
	if err := client.FunctionInto(ctx, "comp", "messages:list", Args{"a": 1}, &out); err != nil || !out.OK {
		t.Fatalf("FunctionInto = (%+v, %v)", out, err)
	}
	req = ts.lastRequest(t)
	if req.Path != "/api/function" || req.Body["componentPath"] != "comp" {
		t.Fatalf("function request = %#v", req)
	}
	if _, isArray := req.Body["args"].([]interface{}); isArray {
		t.Fatal("function args must be the object, not an array")
	}
	if _, err := client.Function(ctx, "", "messages:list", nil); err != nil {
		t.Fatal(err)
	}
	if _, present := ts.lastRequest(t).Body["componentPath"]; present {
		t.Fatal("empty componentPath must be omitted")
	}

	// Into with *interface{} and invalid out.
	var anything interface{}
	if err := client.QueryInto(ctx, "messages:list", nil, &anything); err != nil {
		t.Fatal(err)
	}
	if err := client.QueryInto(ctx, "messages:list", nil, nil); err == nil {
		t.Fatal("QueryInto with nil out expected error")
	}
	var wrong struct {
		OK string `json:"ok"`
	}
	if err := client.QueryInto(ctx, "messages:list", nil, &wrong); err == nil {
		t.Fatal("QueryInto with mismatched out expected error")
	}
	if err := client.MutationInto(ctx, "messages:send", nil, nil); err == nil {
		t.Fatal("MutationInto with nil out expected error")
	}
	if err := client.ActionInto(ctx, "actions:send", nil, nil); err == nil {
		t.Fatal("ActionInto with nil out expected error")
	}
	if err := client.FunctionInto(ctx, "", "messages:list", nil, nil); err == nil {
		t.Fatal("FunctionInto with nil out expected error")
	}

	if _, err := client.Query(ctx, "  ", nil); err == nil {
		t.Fatal("empty function path expected error")
	}
	if _, err := client.Query(ctx, "messages:list", Args{"bad": make(chan int)}); err == nil {
		t.Fatal("unencodable args expected error")
	}
}

func TestAuthHeaders(t *testing.T) {
	ts := newTestServer(t)
	ctx := context.Background()

	client, err := NewWithOptions(ctx, ts.URL, WithAuth("jwt-token"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close(nil) }() //nolint:staticcheck // nil ctx is part of the API contract
	if _, err := client.Query(ctx, "a:b", nil); err != nil {
		t.Fatal(err)
	}
	if got := ts.lastRequest(t).Auth; got != "Bearer jwt-token" {
		t.Fatalf("auth header = %q", got)
	}

	client.SetAuth("other-jwt")
	if _, err := client.Query(ctx, "a:b", nil); err != nil {
		t.Fatal(err)
	}
	if got := ts.lastRequest(t).Auth; got != "Bearer other-jwt" {
		t.Fatalf("auth header after SetAuth = %q", got)
	}

	if err := client.SetAdminAuth("deploy-key", map[string]interface{}{"subject": "user-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Query(ctx, "a:b", nil); err != nil {
		t.Fatal(err)
	}
	if got := ts.lastRequest(t).Auth; !strings.HasPrefix(got, "Convex deploy-key:") {
		t.Fatalf("admin auth header = %q", got)
	}
	if err := client.SetAdminAuth("key", map[string]interface{}{"bad": make(chan int)}); err == nil {
		t.Fatal("SetAdminAuth with bad identity expected error")
	}

	client.ClearAuth()
	if _, err := client.Query(ctx, "a:b", nil); err != nil {
		t.Fatal(err)
	}
	if got := ts.lastRequest(t).Auth; got != "" {
		t.Fatalf("auth header after ClearAuth = %q", got)
	}

	admin, err := NewWithOptions(ctx, ts.URL, WithAdminAuth("plain-key", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close(nil) }() //nolint:staticcheck // nil ctx is part of the API contract
	if _, err := admin.Query(ctx, "a:b", nil); err != nil {
		t.Fatal(err)
	}
	if got := ts.lastRequest(t).Auth; got != "Convex plain-key" {
		t.Fatalf("admin auth header = %q", got)
	}
}

func TestFunctionAndHTTPErrors(t *testing.T) {
	ts := newTestServer(t)
	client, err := New(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close(nil) }() //nolint:staticcheck // nil ctx is part of the API contract
	ctx := context.Background()

	// Function error with errorData: returned, not error-logged.
	ts.handler = func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(560)
		_, _ = w.Write([]byte(`{"status":"error","errorMessage":"nope","errorData":{"code":42},"logLines":["fn log"]}`))
	}
	var callErr error
	_, stderr := captureOutput(t, func() {
		_, callErr = client.Query(ctx, "a:b", nil)
	})
	var convexErr *Error
	if !errors.As(callErr, &convexErr) || convexErr.Message != "nope" {
		t.Fatalf("function error = %#v", callErr)
	}
	data, ok := convexErr.Data.(map[string]interface{})
	if !ok || data["code"] != float64(42) {
		t.Fatalf("error data = %#v", convexErr.Data)
	}
	if strings.Contains(stderr, "CONVEX_QUERY") {
		t.Fatalf("function error must not be error-logged: %q", stderr)
	}
	if convexErr.Error() != "convex: nope" {
		t.Fatalf("Error() = %q", convexErr.Error())
	}

	// Function error without errorData, HTTP 200.
	ts.handler = func(w http.ResponseWriter, r *http.Request, body []byte) {
		_, _ = w.Write([]byte(`{"status":"error","errorMessage":"plain"}`))
	}
	_, err = client.Mutation(ctx, "a:b", nil)
	if !errors.As(err, &convexErr) || convexErr.Data != nil {
		t.Fatalf("plain function error = %#v", err)
	}

	// Malformed errorData.
	ts.handler = func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(560)
		_, _ = w.Write([]byte(`{"status":"error","errorMessage":"x","errorData":{"$integer":"AA=="}}`))
	}
	if _, err := client.Action(ctx, "a:b", nil); err == nil {
		t.Fatal("malformed errorData expected error")
	}

	// HTTP failure with body and without body.
	ts.handler = func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("upstream down"))
	}
	_, err = client.Query(ctx, "a:b", nil)
	if !errors.As(err, &convexErr) || convexErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("HTTP error = %#v", err)
	}
	if !strings.Contains(convexErr.Error(), "HTTP 502") {
		t.Fatalf("Error() = %q", convexErr.Error())
	}
	ts.handler = func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusTeapot)
	}
	_, err = client.Query(ctx, "a:b", nil)
	if !errors.As(err, &convexErr) || convexErr.Message != http.StatusText(http.StatusTeapot) {
		t.Fatalf("empty HTTP error = %#v", err)
	}

	// Malformed JSON and invalid status and malformed success value.
	ts.handler = func(w http.ResponseWriter, r *http.Request, body []byte) {
		_, _ = w.Write([]byte("not json"))
	}
	if _, err := client.Query(ctx, "a:b", nil); err == nil {
		t.Fatal("malformed JSON expected error")
	}
	ts.handler = func(w http.ResponseWriter, r *http.Request, body []byte) {
		_, _ = w.Write([]byte(`{"status":"weird"}`))
	}
	if _, err := client.Query(ctx, "a:b", nil); err == nil {
		t.Fatal("invalid status expected error")
	}
	ts.handler = func(w http.ResponseWriter, r *http.Request, body []byte) {
		_, _ = w.Write([]byte(`{"status":"success","value":{"$bytes":123}}`))
	}
	if _, err := client.Query(ctx, "a:b", nil); err == nil {
		t.Fatal("malformed success value expected error")
	}
	// Success with no value decodes to nil.
	ts.handler = func(w http.ResponseWriter, r *http.Request, body []byte) {
		_, _ = w.Write([]byte(`{"status":"success"}`))
	}
	value, err := client.Query(ctx, "a:b", nil)
	if err != nil || value != nil {
		t.Fatalf("empty success = (%#v, %v)", value, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (failingBody) Close() error             { return nil }

func TestTransportErrors(t *testing.T) {
	ctx := context.Background()
	// Transport failure during construction ping.
	failing := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("dial failed")
	})}
	if _, err := NewWithOptions(ctx, "https://example.convex.cloud", WithHTTPClient(failing)); err == nil {
		t.Fatal("transport failure expected error")
	}

	// Body read failure after a successful ping.
	var calls atomic.Int64
	flaky := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ts":"1"}`)),
				Header:     make(http.Header),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       failingBody{},
			Header:     make(http.Header),
		}, nil
	})}
	client, err := NewWithOptions(ctx, "https://example.convex.cloud", WithHTTPClient(flaky), WithTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close(nil) }() //nolint:staticcheck // nil ctx is part of the API contract
	if _, err := client.Query(ctx, "a:b", nil); err == nil {
		t.Fatal("body read failure expected error")
	}

	// Invalid request URL via a hand-built client.
	broken := &Client{URI: "://bad", httpClient: http.DefaultClient, mutationSem: make(chan struct{}, 1)}
	broken.log, _ = log.New("")
	if _, err := broken.Query(ctx, "a:b", nil); err == nil {
		t.Fatal("invalid URL expected error")
	}
}

func TestReadyFailures(t *testing.T) {
	var mode atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			_, _ = w.Write([]byte(`{"ts":"1"}`))
		case 1:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
		case 3:
			_, _ = w.Write([]byte("not json"))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()
	client, err := New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close(nil) }() //nolint:staticcheck // nil ctx is part of the API contract
	for modeValue := int64(1); modeValue <= 4; modeValue++ {
		mode.Store(modeValue)
		if err := client.Ready(nil); err == nil { //nolint:staticcheck // nil ctx is part of the API contract
			t.Fatalf("Ready mode %d expected error", modeValue)
		}
	}
	mode.Store(0)
	if err := client.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestMutationSerialisation(t *testing.T) {
	ts := newTestServer(t)
	client, err := New(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close(nil) }() //nolint:staticcheck // nil ctx is part of the API contract

	arrived := make(chan string, 4)
	release := make(chan struct{})
	var once sync.Once
	ts.mu.Lock()
	ts.handler = func(w http.ResponseWriter, r *http.Request, body []byte) {
		var decoded map[string]interface{}
		_ = json.Unmarshal(body, &decoded)
		arrived <- decoded["path"].(string)
		once.Do(func() { <-release })
		_, _ = w.Write([]byte(`{"status":"success","value":null}`))
	}
	ts.mu.Unlock()

	done := make(chan error, 2)
	go func() {
		_, err := client.Mutation(context.Background(), "first:run", nil)
		done <- err
	}()
	if got := <-arrived; got != "first:run" {
		t.Fatalf("first arrival = %q", got)
	}
	go func() {
		_, err := client.Mutation(context.Background(), "second:run", nil)
		done <- err
	}()
	select {
	case got := <-arrived:
		t.Fatalf("second mutation %q ran while first was in flight", got)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if got := <-arrived; got != "second:run" {
		t.Fatalf("second arrival = %q", got)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}

	// A queued mutation whose context is cancelled while waiting fails.
	release2 := make(chan struct{})
	ts.mu.Lock()
	ts.handler = func(w http.ResponseWriter, r *http.Request, body []byte) {
		arrived <- "blocker"
		<-release2
		_, _ = w.Write([]byte(`{"status":"success","value":null}`))
	}
	ts.mu.Unlock()
	go func() {
		_, err := client.Mutation(context.Background(), "blocker:run", nil)
		done <- err
	}()
	<-arrived
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Mutation(ctx, "queued:run", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued cancelled mutation error = %v", err)
	}
	close(release2)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestIntoFunctionErrors(t *testing.T) {
	ts := newTestServer(t)
	client, err := New(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close(nil) }() //nolint:staticcheck // nil ctx is part of the API contract
	ts.handler = func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(560)
		_, _ = w.Write([]byte(`{"status":"error","errorMessage":"nope"}`))
	}
	var out struct{}
	if err := client.QueryInto(context.Background(), "a:b", nil, &out); err == nil {
		t.Fatal("QueryInto function error expected")
	}
	if err := client.MutationInto(context.Background(), "a:b", nil, &out); err == nil {
		t.Fatal("MutationInto function error expected")
	}
	if err := client.ActionInto(context.Background(), "a:b", nil, &out); err == nil {
		t.Fatal("ActionInto function error expected")
	}
	if err := client.FunctionInto(context.Background(), "", "a:b", nil, &out); err == nil {
		t.Fatal("FunctionInto function error expected")
	}
	ts.handler = nil
	if _, err := client.Mutation(nil, "a:b", nil); err != nil { //nolint:staticcheck // nil ctx is part of the API contract
		t.Fatal(err)
	}
}
