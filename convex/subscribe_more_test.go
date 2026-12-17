package convex

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestUpdateDecode(t *testing.T) {
	var rows []struct {
		Body string `json:"body"`
	}
	err := Update{Value: []interface{}{map[string]interface{}{"body": "hi"}}}.Decode(&rows)
	if err != nil || len(rows) != 1 || rows[0].Body != "hi" {
		t.Fatalf("Decode = %v, %+v", err, rows)
	}
	boom := errors.New("boom")
	if err := (Update{Err: boom}).Decode(&rows); err != boom {
		t.Fatalf("Decode err = %v", err)
	}
	var n int
	if err := (Update{Value: "text"}).Decode(&n); err == nil {
		t.Fatal("Decode type mismatch should fail")
	}
}

func TestSubscriptionDeliverCoalesces(t *testing.T) {
	sub := &Subscription{
		updates: make(chan Update, 1),
		done:    make(chan struct{}),
		engine:  &syncEngine{queries: map[string]*syncQuery{}, byID: map[int]*syncQuery{}},
	}
	sub.deliver(Update{Value: 1})
	sub.deliver(Update{Value: 2})
	sub.deliver(Update{Value: 3})
	if got := <-sub.updates; got.Value != 3 {
		t.Fatalf("coalesced value = %v, want latest 3", got.Value)
	}
	if err := sub.Close(); err != nil {
		t.Fatal(err)
	}
	sub.deliver(Update{Value: 4}) // after Close: dropped, no panic
}

func TestSubscribeValidation(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)

	if _, err := client.Subscribe(context.Background(), "  ", nil); err == nil {
		t.Fatal("empty path should fail")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Subscribe(ctx, "messages:list", nil); err == nil {
		t.Fatal("cancelled ctx should fail")
	}
	if _, err := client.Subscribe(context.Background(), "messages:list",
		Args{"bad": make(chan int)}); err == nil {
		t.Fatal("unencodable args should fail")
	}
	// nil ctx is accepted.
	sub, err := client.Subscribe(nil, "messages:list", nil) //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil {
		t.Fatal(err)
	}
	_ = sub.Close()
	if _, err := SubscribeInto[int](context.Background(), client, "", nil); err == nil {
		t.Fatal("SubscribeInto empty path should fail")
	}

	closed := newSubscribeClient(t, fake, WithAuth("distinct"))
	_ = closed.Close(context.Background())
	if _, err := closed.Subscribe(context.Background(), "messages:list", nil); err != ErrClosed {
		t.Fatalf("closed client Subscribe err = %v", err)
	}
}

func TestSubscribeEngineClosed(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)
	client.syncEngine().close()
	if _, err := client.Subscribe(context.Background(), "messages:list", nil); err != ErrClosed {
		t.Fatalf("Subscribe with closed engine err = %v", err)
	}
	// Engine close is idempotent, with and without a connection.
	client.syncEngine().close()
}

func TestCanonicalPath(t *testing.T) {
	for path, want := range map[string]string{
		"messages:list":    "messages:list",
		"messages":         "messages:default",
		"messages.js:list": "messages:list",
		"a/b:c":            "a/b:c",
	} {
		if got := canonicalPath(path); got != want {
			t.Errorf("canonicalPath(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestSyncURL(t *testing.T) {
	engine := &syncEngine{client: &Client{URI: "https://example.convex.cloud"}}
	got, err := engine.syncURL()
	if err != nil || got != "wss://example.convex.cloud/api/"+syncClientVersion+"/sync" {
		t.Fatalf("syncURL = %q, %v", got, err)
	}
	engine.client.URI = "http://localhost:3210/prefix?x=1#frag"
	got, err = engine.syncURL()
	if err != nil || got != "ws://localhost:3210/prefix/api/"+syncClientVersion+"/sync" {
		t.Fatalf("syncURL = %q, %v", got, err)
	}
	engine.client.URI = "ftp://example.com"
	if _, err := engine.syncURL(); err == nil {
		t.Fatal("ftp scheme should fail")
	}
	engine.client.URI = "http://exa mple.com"
	if _, err := engine.syncURL(); err == nil {
		t.Fatal("unparseable URI should fail")
	}
}

func TestSubscribeReauth(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)
	sub, err := client.Subscribe(context.Background(), "messages:list", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	fake.waitMessage(t, "ModifyQuerySet")

	client.SetAuth("user-token")
	auth := fake.waitMessage(t, "Authenticate")
	if auth.body["tokenType"] != "User" || auth.body["value"] != "user-token" {
		t.Fatalf("SetAuth Authenticate = %v", auth.body)
	}
	if err := client.SetAdminAuth("deploy-key", nil); err != nil {
		t.Fatal(err)
	}
	auth = fake.waitMessage(t, "Authenticate")
	if auth.body["tokenType"] != "Admin" || auth.body["value"] != "deploy-key" {
		t.Fatalf("SetAdminAuth Authenticate = %v", auth.body)
	}
	if _, ok := auth.body["impersonating"]; ok {
		t.Fatalf("unexpected impersonating in %v", auth.body)
	}
	client.ClearAuth()
	auth = fake.waitMessage(t, "Authenticate")
	if auth.body["tokenType"] != "None" {
		t.Fatalf("ClearAuth Authenticate = %v", auth.body)
	}
}

func TestReauthWithoutConnection(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)
	engine := client.syncEngine() // created, never started, no conn
	engine.reauth()
	engine.close()
	engine.reauth() // closed: no-op
}

func TestSubscribeFatalAndAuthErrors(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)
	sub, err := client.Subscribe(context.Background(), "messages:list", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	fake.waitMessage(t, "ModifyQuerySet")

	fake.send(t, 0, map[string]interface{}{"type": "Ping"})
	fake.send(t, 0, map[string]interface{}{"type": "SomethingFuture"})
	fake.send(t, 0, map[string]interface{}{"type": "AuthError", "errorMessage": "bad key"})
	update := recvUpdate(t, sub)
	var fnErr *Error
	if !errors.As(update.Err, &fnErr) || fnErr.Message != "bad key" {
		t.Fatalf("AuthError update = %v", update.Err)
	}
	// Socket dropped and resubscribed on a fresh connection.
	connect := fake.waitMessage(t, "Connect")
	if connect.conn != 1 {
		t.Fatalf("reconnect on conn %d, want 1", connect.conn)
	}
	fake.waitMessage(t, "ModifyQuerySet")
	fake.send(t, 1, map[string]interface{}{"type": "FatalError"})
	update = recvUpdate(t, sub)
	if !errors.As(update.Err, &fnErr) || fnErr.Message != "FatalError" {
		t.Fatalf("FatalError update = %v", update.Err)
	}
}

func TestHandleMessageEdgeCases(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)
	sub, err := client.Subscribe(context.Background(), "messages:list", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	fake.waitMessage(t, "ModifyQuerySet")
	engine := client.syncEngine()

	engine.handleMessage([]byte("not json"))
	engine.handleMessage([]byte(`{"type":"Transition","modifications":[
		{"type":"QueryUpdated","queryId":99,"value":1},
		{"type":"QueryRemoved","queryId":0},
		{"type":"SomethingElse","queryId":0},
		{"type":"QueryUpdated","queryId":0,"value":{"$integer":"zz"},"logLines":["hello"]},
		{"type":"QueryFailed","queryId":0,"errorMessage":"plain"},
		{"type":"QueryFailed","queryId":0,"errorMessage":"bad data","errorData":{"$integer":"zz"}}
	]}`))
	// Latest-value coalescing: only the last of the three updates remains.
	update := recvUpdate(t, sub)
	var fnErr *Error
	if !errors.As(update.Err, &fnErr) || fnErr.Message != "bad data" || fnErr.Data != nil {
		t.Fatalf("last update = %+v", update)
	}
}

func TestSubscribeIntoDecodeErrorAndCoalesce(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)
	sub, err := SubscribeInto[int](context.Background(), client, "counter:get", nil)
	if err != nil {
		t.Fatal(err)
	}
	fake.waitMessage(t, "ModifyQuerySet")
	fake.send(t, 0, transition(queryUpdated(0, "not-a-number")))
	select {
	case update := <-sub.Updates():
		if update.Err == nil {
			t.Fatalf("typed decode update = %+v, want Err", update)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for typed update")
	}
	fake.send(t, 0, transition(map[string]interface{}{
		"type": "QueryFailed", "queryId": 0, "errorMessage": "boom", "logLines": []string{},
	}))
	select {
	case update := <-sub.Updates():
		if update.Err == nil || !strings.Contains(update.Err.Error(), "boom") {
			t.Fatalf("typed failed update = %+v", update)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for typed failure")
	}
	if err := sub.Close(); err != nil {
		t.Fatal(err)
	}
	if err := sub.Close(); err != nil {
		t.Fatal(err)
	}
	for range sub.Updates() {
	}
}

func TestEngineWriteErrors(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)
	sub, err := client.Subscribe(context.Background(), "messages:list", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	fake.waitMessage(t, "ModifyQuerySet")
	engine := client.syncEngine()
	engine.mu.Lock()
	conn := engine.conn
	engine.mu.Unlock()
	engine.write(conn, map[string]interface{}{"bad": make(chan int)})
	_ = conn.Close(websocket.StatusAbnormalClosure, "")
	engine.write(conn, map[string]interface{}{"type": "Ping"})
}

func TestConnectAndReadErrors(t *testing.T) {
	client := &Client{URI: "ftp://example.com", httpClient: &http.Client{}}
	engine := &syncEngine{client: client, queries: map[string]*syncQuery{},
		byID: map[int]*syncQuery{}, done: make(chan struct{})}
	if err := engine.connectAndRead(func() {}); err == nil {
		t.Fatal("bad scheme should fail")
	}
	client.URI = "http://127.0.0.1:1"
	if err := engine.connectAndRead(func() {}); err == nil {
		t.Fatal("dial to closed port should fail")
	}
}

type closeEngineTransport struct {
	base   http.RoundTripper
	engine *syncEngine
}

func (transport closeEngineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := transport.base.RoundTrip(req)
	transport.engine.close()
	return resp, err
}

func TestConnectAndReadClosedDuringDial(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)
	engine := client.syncEngine()
	client.httpClient = &http.Client{Transport: closeEngineTransport{
		base: http.DefaultTransport, engine: engine,
	}}
	if err := engine.connectAndRead(func() {}); err != nil {
		t.Fatalf("closed during dial err = %v, want nil", err)
	}
}

func TestRunStopsOnCloseDuringBackoff(t *testing.T) {
	client := &Client{URI: "http://127.0.0.1:1", httpClient: &http.Client{}}
	engine := &syncEngine{client: client, queries: map[string]*syncQuery{},
		byID: map[int]*syncQuery{}, done: make(chan struct{}),
		reconnectBackoff: time.Hour, pingInterval: time.Hour}
	done := make(chan struct{})
	go func() { engine.run(); close(done) }()
	time.Sleep(100 * time.Millisecond)
	engine.close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop after close")
	}
}

func TestRemoveAndSendAddWithoutConnection(t *testing.T) {
	client := &Client{URI: "http://127.0.0.1:1", httpClient: &http.Client{}}
	engine := &syncEngine{client: client, queries: map[string]*syncQuery{},
		byID: map[int]*syncQuery{}, done: make(chan struct{}), started: true}
	sub := &Subscription{engine: engine, updates: make(chan Update, 1), done: make(chan struct{})}
	if err := engine.addSubscription(sub, "messages:list", map[string]interface{}{}, "k"); err != nil {
		t.Fatal(err)
	}
	engine.sendAdd(sub.query)                  // no conn: no-op
	engine.removeSubscription(&Subscription{}) // no query: no-op
	_ = sub.Close()                            // last subscriber, no conn
	engine.sendAdd(sub.query)                  // query no longer live
	engine.close()
	engine.sendAdd(sub.query) // closed: no-op
}

func TestSubscribeWithTimeoutClient(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake, WithTimeout(50*time.Millisecond))
	sub, err := client.Subscribe(context.Background(), "messages:list", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	fake.waitMessage(t, "ModifyQuerySet")
	// Past the HTTP timeout, the socket must still deliver.
	time.Sleep(150 * time.Millisecond)
	fake.send(t, 0, transition(queryUpdated(0, "alive")))
	if got := recvUpdate(t, sub).Value; got != "alive" {
		t.Fatalf("update = %v", got)
	}
}

func TestHeartbeatPing(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)
	client.syncEngine().pingInterval = 10 * time.Millisecond
	sub, err := client.Subscribe(context.Background(), "messages:list", nil)
	if err != nil {
		t.Fatal(err)
	}
	fake.waitMessage(t, "ModifyQuerySet")
	time.Sleep(60 * time.Millisecond) // several successful pings
	_ = sub.Close()
	_ = client.Close(context.Background())
}

func TestTypedForwardBranches(t *testing.T) {
	typed := &TypedSubscription[int]{
		updates: make(chan TypedUpdate[int], 1),
		done:    make(chan struct{}),
	}
	if !typed.forward(Update{Value: float64(1)}) {
		t.Fatal("forward should continue")
	}
	if !typed.forward(Update{Value: float64(2)}) { // coalesces over 1
		t.Fatal("forward should continue")
	}
	if got := <-typed.updates; got.Value != 2 {
		t.Fatalf("forwarded = %v, want 2", got.Value)
	}
	close(typed.done)
	typed.updates <- TypedUpdate[int]{Value: 9} // full buffer + done
	if typed.forward(Update{Value: float64(3)}) {
		// Either the drain-then-send or done arm may win; both are valid,
		// but the value must not be lost silently if it reported true.
		if got := <-typed.updates; got.Value != 3 {
			t.Fatalf("forwarded after done = %v", got.Value)
		}
	}
}

func TestNewSessionIDFallback(t *testing.T) {
	original := randRead
	randRead = func([]byte) (int, error) { return 0, errors.New("no entropy") }
	defer func() { randRead = original }()
	if id := newSessionID(); !strings.HasPrefix(id, "go-lib-") {
		t.Fatalf("fallback session id = %q", id)
	}
	randRead = original
	if id := newSessionID(); len(id) != 36 {
		t.Fatalf("session id = %q", id)
	}
}

func TestSendAddRemovedQueryAndClientCloseSubs(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake, WithAuth("closer"))
	sub, err := client.Subscribe(context.Background(), "messages:list", nil)
	if err != nil {
		t.Fatal(err)
	}
	fake.waitMessage(t, "ModifyQuerySet")
	query := sub.query
	_ = sub.Close()
	fake.waitMessage(t, "ModifyQuerySet") // Remove
	client.syncEngine().sendAdd(query)    // no longer live: no-op

	sub, err = client.Subscribe(context.Background(), "messages:list", nil)
	if err != nil {
		t.Fatal(err)
	}
	fake.waitMessage(t, "ModifyQuerySet")
	_ = client.Close(context.Background()) // closes live subscriptions
	if _, ok := <-sub.Updates(); ok {
		if _, ok := <-sub.Updates(); ok {
			t.Fatal("updates not closed by Client.Close")
		}
	}
}

func TestHeartbeatPingFailure(t *testing.T) {
	fake := newFakeSync(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(fake.URL, "http") + "/api/" + syncClientVersion + "/sync"
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(websocket.StatusAbnormalClosure, "")
	engine := &syncEngine{done: make(chan struct{}), pingInterval: 5 * time.Millisecond}
	done := make(chan struct{})
	go func() { engine.heartbeat(conn, make(chan struct{})); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat did not exit on ping failure")
	}
}

func TestTypedForwardUnbufferedAndDone(t *testing.T) {
	typed := &TypedSubscription[int]{
		updates: make(chan TypedUpdate[int]), // unbuffered, no reader
		done:    make(chan struct{}),
	}
	if !typed.forward(Update{Value: float64(1)}) {
		t.Fatal("forward with no reader should drop and continue")
	}
	close(typed.done)
	if typed.forward(Update{Value: float64(2)}) {
		t.Fatal("forward after done should report closing")
	}
}

func TestTypedRunStopsOnDone(t *testing.T) {
	sub := &Subscription{updates: make(chan Update, 1), done: make(chan struct{})}
	typed := &TypedSubscription[int]{
		sub:     sub,
		updates: make(chan TypedUpdate[int], 1),
		done:    make(chan struct{}),
	}
	typed.updates <- TypedUpdate[int]{Value: 1} // full buffer
	close(typed.done)
	sub.updates <- Update{Value: float64(2)}
	typed.run() // forward reports closing, run returns and closes updates
	if got := <-typed.updates; got.Value != 1 {
		t.Fatalf("buffered = %v", got.Value)
	}
	if _, ok := <-typed.updates; ok {
		t.Fatal("typed updates not closed")
	}
}
