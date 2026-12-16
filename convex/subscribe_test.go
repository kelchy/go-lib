package convex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeSync is a fake Convex deployment: query_ts over HTTP plus the sync
// WebSocket, recording every client message for the test to drive.
type fakeSync struct {
	*httptest.Server
	mu    sync.Mutex
	conns []*websocket.Conn
	msgs  chan fakeMessage
}

type fakeMessage struct {
	conn int
	body map[string]interface{}
}

func newFakeSync(t *testing.T) *fakeSync {
	t.Helper()
	fake := &fakeSync{msgs: make(chan fakeMessage, 64)}
	fake.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/query_ts":
			_, _ = w.Write([]byte(`{"ts":"123"}`))
		case "/api/" + syncClientVersion + "/sync":
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			fake.mu.Lock()
			index := len(fake.conns)
			fake.conns = append(fake.conns, conn)
			fake.mu.Unlock()
			for {
				_, raw, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var body map[string]interface{}
				if err := json.Unmarshal(raw, &body); err == nil {
					fake.msgs <- fakeMessage{conn: index, body: body}
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fake.Close)
	return fake
}

func (fake *fakeSync) waitMessage(t *testing.T, kind string) fakeMessage {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-fake.msgs:
			if msg.body["type"] == kind {
				return msg
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s message", kind)
		}
	}
}

func (fake *fakeSync) expectNoMessage(t *testing.T, kind string, within time.Duration) {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case msg := <-fake.msgs:
			if msg.body["type"] == kind {
				t.Fatalf("unexpected %s message: %v", kind, msg.body)
			}
		case <-deadline:
			return
		}
	}
}

func (fake *fakeSync) send(t *testing.T, conn int, message map[string]interface{}) {
	t.Helper()
	fake.mu.Lock()
	target := fake.conns[conn]
	fake.mu.Unlock()
	raw, _ := json.Marshal(message)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := target.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
}

func transition(modifications ...map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{"type": "Transition", "modifications": modifications}
}

func queryUpdated(queryID int, value interface{}) map[string]interface{} {
	return map[string]interface{}{
		"type": "QueryUpdated", "queryId": queryID, "value": value, "logLines": []string{},
	}
}

func recvUpdate(t *testing.T, sub *Subscription) Update {
	t.Helper()
	select {
	case update, ok := <-sub.Updates():
		if !ok {
			t.Fatal("updates channel closed")
		}
		return update
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for update")
		return Update{}
	}
}

func newSubscribeClient(t *testing.T, fake *fakeSync, opts ...Option) *Client {
	t.Helper()
	client, err := NewWithOptions(context.Background(), fake.URL, opts...)
	if err != nil {
		t.Fatal(err)
	}
	client.syncEngine().reconnectBackoff = 10 * time.Millisecond
	t.Cleanup(func() { _ = client.Close(context.Background()) })
	return client
}

func TestSubscribeUpdatesAndFailure(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)

	sub, err := client.Subscribe(context.Background(), "messages:list", Args{"channel": "general"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()

	connect := fake.waitMessage(t, "Connect")
	if connect.body["sessionId"] == "" || connect.body["connectionCount"] != float64(0) {
		t.Fatalf("Connect = %v", connect.body)
	}
	modify := fake.waitMessage(t, "ModifyQuerySet")
	mods := modify.body["modifications"].([]interface{})
	add := mods[0].(map[string]interface{})
	if add["type"] != "Add" || add["udfPath"] != "messages:list" {
		t.Fatalf("Add = %v", add)
	}
	args := add["args"].([]interface{})[0].(map[string]interface{})
	if args["channel"] != "general" {
		t.Fatalf("Add args = %v", args)
	}

	fake.send(t, 0, transition(queryUpdated(0, []interface{}{
		map[string]interface{}{"body": "hi"},
	})))
	update := recvUpdate(t, sub)
	rows, ok := update.Value.([]interface{})
	if !ok || len(rows) != 1 || rows[0].(map[string]interface{})["body"] != "hi" {
		t.Fatalf("first update = %#v", update.Value)
	}

	fake.send(t, 0, transition(queryUpdated(0, []interface{}{})))
	if update := recvUpdate(t, sub); len(update.Value.([]interface{})) != 0 {
		t.Fatalf("second update = %#v", update.Value)
	}

	fake.send(t, 0, transition(map[string]interface{}{
		"type": "QueryFailed", "queryId": 0, "errorMessage": "boom",
		"errorData": map[string]interface{}{"code": 1}, "logLines": []string{},
	}))
	update = recvUpdate(t, sub)
	var fnErr *Error
	if !errors.As(update.Err, &fnErr) || fnErr.Message != "boom" {
		t.Fatalf("failed update err = %v", update.Err)
	}
	if fnErr.Data.(map[string]interface{})["code"] != float64(1) {
		t.Fatalf("failed update data = %#v", fnErr.Data)
	}
}

func TestSubscribeDedupeAndRemove(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)
	args := Args{"channel": "general"}

	first, err := client.Subscribe(context.Background(), "messages:list", args)
	if err != nil {
		t.Fatal(err)
	}
	fake.waitMessage(t, "ModifyQuerySet")

	second, err := client.Subscribe(context.Background(), "messages:list", args)
	if err != nil {
		t.Fatal(err)
	}
	// Identical path+args shares one server query: no second Add.
	fake.expectNoMessage(t, "ModifyQuerySet", 300*time.Millisecond)

	fake.send(t, 0, transition(queryUpdated(0, "shared")))
	if got := recvUpdate(t, first).Value; got != "shared" {
		t.Fatalf("first update = %v", got)
	}
	if got := recvUpdate(t, second).Value; got != "shared" {
		t.Fatalf("second update = %v", got)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	// One subscriber remains: still no Remove.
	fake.expectNoMessage(t, "ModifyQuerySet", 300*time.Millisecond)

	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	modify := fake.waitMessage(t, "ModifyQuerySet")
	mods := modify.body["modifications"].([]interface{})
	remove := mods[0].(map[string]interface{})
	if remove["type"] != "Remove" || remove["queryId"] != float64(0) {
		t.Fatalf("Remove = %v", remove)
	}
	// Close is idempotent and closes Updates.
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := <-second.Updates(); ok {
		t.Fatal("updates channel not closed after Close")
	}
}

func TestSubscribeReconnectResubscribes(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)

	sub, err := client.Subscribe(context.Background(), "messages:list", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	fake.waitMessage(t, "ModifyQuerySet")
	fake.send(t, 0, transition(queryUpdated(0, "before")))
	if got := recvUpdate(t, sub).Value; got != "before" {
		t.Fatalf("update = %v", got)
	}

	fake.mu.Lock()
	_ = fake.conns[0].Close(websocket.StatusAbnormalClosure, "drop")
	fake.mu.Unlock()

	connect := fake.waitMessage(t, "Connect")
	if connect.conn != 1 || connect.body["connectionCount"] != float64(1) {
		t.Fatalf("reconnect Connect = %v on conn %d", connect.body, connect.conn)
	}
	modify := fake.waitMessage(t, "ModifyQuerySet")
	if modify.conn != 1 {
		t.Fatalf("resubscribe on conn %d, want 1", modify.conn)
	}
	mods := modify.body["modifications"].([]interface{})
	if len(mods) != 1 || mods[0].(map[string]interface{})["type"] != "Add" {
		t.Fatalf("resubscribe modifications = %v", mods)
	}
	if modify.body["baseVersion"] != float64(0) || modify.body["newVersion"] != float64(1) {
		t.Fatalf("resubscribe versions = %v", modify.body)
	}

	fake.send(t, 1, transition(queryUpdated(0, "after")))
	if got := recvUpdate(t, sub).Value; got != "after" {
		t.Fatalf("update after reconnect = %v", got)
	}
}

func TestSubscribeAdminAuthAndContextCancel(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake,
		WithAdminAuth("deploy-key", map[string]interface{}{"subject": "tester"}))

	ctx, cancel := context.WithCancel(context.Background())
	sub, err := client.Subscribe(ctx, "inbox:pending", Args{"ownerId": "pod-1"})
	if err != nil {
		t.Fatal(err)
	}
	auth := fake.waitMessage(t, "Authenticate")
	if auth.body["tokenType"] != "Admin" || auth.body["value"] != "deploy-key" {
		t.Fatalf("Authenticate = %v", auth.body)
	}
	if auth.body["impersonating"].(map[string]interface{})["subject"] != "tester" {
		t.Fatalf("Authenticate impersonating = %v", auth.body["impersonating"])
	}
	fake.waitMessage(t, "ModifyQuerySet")

	cancel()
	select {
	case _, ok := <-sub.Updates():
		if ok {
			// A queued update may arrive first; the channel must then close.
			if _, ok := <-sub.Updates(); ok {
				t.Fatal("updates channel not closed after ctx cancel")
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("updates channel not closed after ctx cancel")
	}
	modify := fake.waitMessage(t, "ModifyQuerySet")
	mods := modify.body["modifications"].([]interface{})
	if mods[0].(map[string]interface{})["type"] != "Remove" {
		t.Fatalf("ctx cancel modifications = %v", mods)
	}
}

func TestSubscribeIntoTyped(t *testing.T) {
	fake := newFakeSync(t)
	client := newSubscribeClient(t, fake)

	type message struct {
		Body string `json:"body"`
	}
	sub, err := SubscribeInto[[]message](context.Background(), client, "messages:list", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	fake.waitMessage(t, "ModifyQuerySet")

	fake.send(t, 0, transition(queryUpdated(0, []interface{}{
		map[string]interface{}{"body": "typed"},
	})))
	select {
	case update := <-sub.Updates():
		if update.Err != nil || len(update.Value) != 1 || update.Value[0].Body != "typed" {
			t.Fatalf("typed update = %+v", update)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for typed update")
	}
}
