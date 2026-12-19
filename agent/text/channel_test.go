package text

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read boom") }

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("write boom") }

func TestStdinChannel(t *testing.T) {
	var out strings.Builder
	ch := NewStdinChannel(strings.NewReader("hello\n"), &out)
	msg, err := ch.ReadMessage(context.Background())
	if err != nil || msg.Text != "hello" {
		t.Fatalf("%+v %v", msg, err)
	}
	if _, err := ch.ReadMessage(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("err %v", err)
	}
	if err := ch.WriteMessage(context.Background(), Message{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "agent> hi") {
		t.Fatalf("out %q", out.String())
	}
	quiet := NewStdinChannel(errReader{}, errWriter{}, WithPrompt(""))
	if _, err := quiet.ReadMessage(context.Background()); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("err %v", err)
	}
	if err := quiet.WriteMessage(context.Background(), Message{Text: "x"}); err == nil {
		t.Fatal("write error swallowed")
	}
}

func TestRESTChannel(t *testing.T) {
	var gotAuth, gotPath string
	var gotBody restOutbound
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ch, err := NewRESTChannel(server.URL, "secret", WithRecipient("+100"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.WriteMessage(context.Background(), Message{Text: "hi", Metadata: map[string]string{"sender": "+200"}}); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer secret" || gotPath != "/messages" || gotBody.To != "+200" || gotBody.Text != "hi" {
		t.Fatalf("auth %q path %q body %+v", gotAuth, gotPath, gotBody)
	}
	if err := ch.WriteMessage(context.Background(), Message{Text: "yo", Metadata: map[string]string{"to": "+300"}}); err != nil {
		t.Fatal(err)
	}
	if gotBody.To != "+300" {
		t.Fatalf("to %q", gotBody.To)
	}
	if err := ch.WriteMessage(context.Background(), Message{Text: "default"}); err != nil {
		t.Fatal(err)
	}
	if gotBody.To != "+100" {
		t.Fatalf("to %q", gotBody.To)
	}

	// Inbound webhook -> ReadMessage.
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(`{"id":"1","from":"+200","text":"hello"}`))
	rec := httptest.NewRecorder()
	ch.WebhookHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("code %d", rec.Code)
	}
	msg, err := ch.ReadMessage(context.Background())
	if err != nil || msg.Text != "hello" || msg.Metadata["sender"] != "+200" || msg.ID != "1" {
		t.Fatalf("%+v %v", msg, err)
	}
	// Bad method / bad JSON.
	rec = httptest.NewRecorder()
	ch.WebhookHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/webhook", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("code %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	ch.WebhookHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader("{")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code %d", rec.Code)
	}
	// Cancelled read.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ch.ReadMessage(ctx); err == nil {
		t.Fatal("cancelled read succeeded")
	}
}

func TestRESTChannelOptionsAndErrors(t *testing.T) {
	t.Setenv(EnvGatewayURL, "")
	t.Setenv(EnvGatewayAPIKey, "")
	if _, err := NewRESTChannel("", ""); err == nil {
		t.Fatal("empty URL accepted")
	}
	var gotKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Api-Key")
		if r.URL.Path == "/fail" {
			http.Error(w, "nope", http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	t.Setenv(EnvGatewayURL, server.URL)
	t.Setenv(EnvGatewayAPIKey, "envkey")
	ch, err := NewRESTChannel("", "", WithSendPath("/send"), WithAuthHeader("X-Api-Key"), WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.WriteMessage(context.Background(), Message{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if gotKey != "envkey" {
		t.Fatalf("key %q", gotKey)
	}
	fail, _ := NewRESTChannel(server.URL, "", WithSendPath("/fail"))
	if err := fail.WriteMessage(context.Background(), Message{Text: "hi"}); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("err %v", err)
	}
	bad, _ := NewRESTChannel("://bad url", "")
	if err := bad.WriteMessage(context.Background(), Message{Text: "hi"}); err == nil {
		t.Fatal("bad URL accepted")
	}
	down, _ := NewRESTChannel("http://127.0.0.1:1", "")
	if err := down.WriteMessage(context.Background(), Message{Text: "hi"}); err == nil {
		t.Fatal("down gateway accepted")
	}
	// Inbox full.
	full, _ := NewRESTChannel(server.URL, "")
	for i := 0; i < 64; i++ {
		full.inbox <- Message{Text: "x"}
	}
	rec := httptest.NewRecorder()
	full.WebhookHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(`{"text":"hi","metadata":{"a":"b"}}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code %d", rec.Code)
	}
}

func TestRESTChannelIdempotencyKey(t *testing.T) {
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	ch, err := NewRESTChannel(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	// Metadata wins over Message.ID.
	if err := ch.WriteMessage(context.Background(), Message{ID: "msg-1", Text: "hi", Metadata: map[string]string{"idempotency_key": "app-1"}}); err != nil {
		t.Fatal(err)
	}
	// Else Message.ID.
	if err := ch.WriteMessage(context.Background(), Message{ID: "msg-2", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	// Else a new random key per send.
	for range 2 {
		if err := ch.WriteMessage(context.Background(), Message{Text: "hi"}); err != nil {
			t.Fatal(err)
		}
	}
	if keys[0] != "app-1" || keys[1] != "msg-2" {
		t.Fatalf("keys %q", keys)
	}
	if len(keys[2]) != 32 || len(keys[3]) != 32 || keys[2] == keys[3] {
		t.Fatalf("random keys %q", keys[2:])
	}
	// Random source failure: no send without a key.
	orig := randRead
	randRead = func([]byte) (int, error) { return 0, errors.New("rand boom") }
	defer func() { randRead = orig }()
	if err := ch.WriteMessage(context.Background(), Message{Text: "hi"}); err == nil || !strings.Contains(err.Error(), "rand boom") {
		t.Fatalf("err %v", err)
	}
	if len(keys) != 4 {
		t.Fatalf("sent without key: %q", keys)
	}
}

func TestBridgeRESTReplyToSender(t *testing.T) {
	posted := make(chan restOutbound, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body restOutbound
		_ = json.NewDecoder(r.Body).Decode(&body)
		posted <- body
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	ch, err := NewRESTChannel(server.URL, "key")
	if err != nil {
		t.Fatal(err)
	}
	s := session(t, fakeModel{})
	defer func() { _ = s.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Bridge(ctx, ch, s) }()
	req := httptest.NewRequest(http.MethodPost, "/webhook",
		strings.NewReader(`{"id":"1","from":"+200","text":"hello","metadata":{"line":"a"}}`))
	ch.WebhookHandler().ServeHTTP(httptest.NewRecorder(), req)
	gotBody := <-posted
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if gotBody.To != "+200" || gotBody.Text != "echo: hello" || gotBody.Metadata["line"] != "a" {
		t.Fatalf("reply %+v", gotBody)
	}
}
