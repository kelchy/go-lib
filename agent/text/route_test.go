package text

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// routeSession is a controllable Session: by default it echoes
// each turn; tests can override reply, fail sends, or emit events
// by hand.
type routeSession struct {
	mu           sync.Mutex
	sent         []string
	closed       bool
	events       chan Event
	sendErr      error
	reply        func(text string) []Event
	onClose      func()
	closeGate    chan struct{} // when set, Close blocks until it is closed
	closeEntered chan struct{}
}

func newRouteSession() *routeSession {
	return &routeSession{events: make(chan Event, 64), closeEntered: make(chan struct{}, 1)}
}

func (s *routeSession) SendText(_ context.Context, text string) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("session closed")
	}
	s.sent = append(s.sent, text)
	err, reply := s.sendErr, s.reply
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if reply == nil {
		reply = func(text string) []Event {
			return []Event{{Type: EventAgentMessage, Text: "echo: " + text}, {Type: EventTurnComplete}}
		}
	}
	for _, ev := range reply(text) {
		s.events <- ev
	}
	return nil
}

func (s *routeSession) Events() <-chan Event { return s.events }

func (s *routeSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	gate, onClose := s.closeGate, s.onClose
	s.mu.Unlock()
	select {
	case s.closeEntered <- struct{}{}:
	default:
	}
	if gate != nil {
		<-gate
	}
	if onClose != nil {
		onClose()
	}
	s.events <- Event{Type: EventClosed}
	return nil
}

func (s *routeSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *routeSession) sentTexts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sent...)
}

// liveChannel is a Channel the test feeds message by message.
type liveChannel struct {
	in       chan Message
	mu       sync.Mutex
	out      []Message
	writeErr error
}

func newLiveChannel() *liveChannel { return &liveChannel{in: make(chan Message, 64)} }

func (c *liveChannel) ReadMessage(ctx context.Context) (Message, error) {
	select {
	case msg, ok := <-c.in:
		if !ok {
			return Message{}, io.EOF
		}
		return msg, nil
	case <-ctx.Done():
		return Message{}, ctx.Err()
	}
}

func (c *liveChannel) WriteMessage(_ context.Context, msg Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writeErr != nil {
		return c.writeErr
	}
	c.out = append(c.out, msg)
	return nil
}

func (c *liveChannel) setWriteErr(err error) {
	c.mu.Lock()
	c.writeErr = err
	c.mu.Unlock()
}

func (c *liveChannel) replies() []Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Message(nil), c.out...)
}

func (c *liveChannel) send(text, sender string) {
	c.in <- Message{Text: text, Metadata: map[string]string{"sender": sender}}
}

// connector records connect calls and open-session count.
type connector struct {
	mu       sync.Mutex
	keys     []string
	sessions map[string][]*routeSession
	open     int
	maxOpen  int
	make     func(key string, n int) (Session, error)
}

func newConnector() *connector { return &connector{sessions: map[string][]*routeSession{}} }

func (c *connector) connect(_ context.Context, key string) (Session, error) {
	c.mu.Lock()
	c.keys = append(c.keys, key)
	n := len(c.sessions[key])
	makeFn := c.make
	c.mu.Unlock()
	var session Session
	var err error
	if makeFn != nil {
		session, err = makeFn(key, n)
	} else {
		session = newRouteSession()
	}
	if err != nil || session == nil {
		return session, err
	}
	if rs, ok := session.(*routeSession); ok {
		c.mu.Lock()
		c.sessions[key] = append(c.sessions[key], rs)
		c.open++
		if c.open > c.maxOpen {
			c.maxOpen = c.open
		}
		c.mu.Unlock()
		rs.onClose = func() {
			c.mu.Lock()
			c.open--
			c.mu.Unlock()
		}
	}
	return session, nil
}

func (c *connector) connectedKeys() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.keys...)
}

func (c *connector) session(key string, n int) *routeSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.sessions[key]) <= n {
		return nil
	}
	return c.sessions[key][n]
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func runRoute(ctx context.Context, ch Channel, connect func(context.Context, string) (Session, error), opts ...RouteOption) chan error {
	done := make(chan error, 1)
	go func() { done <- Route(ctx, ch, connect, opts...) }()
	return done
}

func awaitRoute(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Route did not return")
		return nil
	}
}

func TestRouteTwoSenders(t *testing.T) {
	conn := newConnector()
	var eventKeys []string
	ch := &fakeChannel{in: []Message{
		{Text: "one", Metadata: map[string]string{"sender": "+1", "line": "a"}},
		{Text: "two", Metadata: map[string]string{"sender": "+2", "line": "b"}},
		{Text: "three", Metadata: map[string]string{"sender": "+1", "line": "a"}},
	}, readErr: io.EOF}
	err := Route(context.Background(), ch, conn.connect, WithRouteEvent(func(key string, e Event) {
		if e.Type == EventAgentMessage {
			eventKeys = append(eventKeys, key)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := conn.connectedKeys(); len(got) != 2 || got[0] != "+1" || got[1] != "+2" {
		t.Fatalf("connects %v", got)
	}
	if got := conn.session("+1", 0).sentTexts(); len(got) != 2 || got[0] != "one" || got[1] != "three" {
		t.Fatalf("+1 sent %v", got)
	}
	if got := conn.session("+2", 0).sentTexts(); len(got) != 1 || got[0] != "two" {
		t.Fatalf("+2 sent %v", got)
	}
	if len(ch.out) != 3 {
		t.Fatalf("out %+v", ch.out)
	}
	byText := map[string]Message{}
	for _, m := range ch.out {
		byText[m.Text] = m
	}
	if byText["echo: one"].Metadata["sender"] != "+1" || byText["echo: two"].Metadata["sender"] != "+2" ||
		byText["echo: three"].Metadata["line"] != "a" {
		t.Fatalf("reply metadata %+v", ch.out)
	}
	if len(eventKeys) != 3 {
		t.Fatalf("event keys %v", eventKeys)
	}
	// EOF: Route returned only after every session closed.
	if !conn.session("+1", 0).isClosed() || !conn.session("+2", 0).isClosed() {
		t.Fatal("sessions not closed on return")
	}
}

func TestRouteDropsAndConnectErrors(t *testing.T) {
	conn := newConnector()
	conn.make = func(key string, _ int) (Session, error) {
		switch key {
		case "bad":
			return nil, errors.New("connect fail")
		case "nilkey":
			return nil, nil
		}
		return newRouteSession(), nil
	}
	var reports []string
	ch := &fakeChannel{in: []Message{
		{Text: "  ", Metadata: map[string]string{"sender": "+1"}},
		{Text: "no key"},
		{Text: "x", Metadata: map[string]string{"sender": "bad"}},
		{Text: "x", Metadata: map[string]string{"sender": "nilkey"}},
		{Text: "hi", Metadata: map[string]string{"sender": "+1"}},
	}, readErr: io.EOF}
	err := Route(context.Background(), ch, conn.connect,
		WithKey(nil), WithIdleTimeout(time.Minute), WithMaxSessions(-1),
		WithRouteEvent(func(key string, e Event) {
			if e.Type == EventError {
				reports = append(reports, key+": "+e.Err.Error())
			}
		}))
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 3 || !strings.HasPrefix(reports[0], ": ") ||
		!strings.Contains(reports[1], "bad: connect fail") ||
		!strings.Contains(reports[2], "nilkey:") {
		t.Fatalf("reports %v", reports)
	}
	if len(ch.out) != 1 || ch.out[0].Metadata["sender"] != "+1" {
		t.Fatalf("out %+v", ch.out)
	}
}

func TestRouteValidationAndCustomKey(t *testing.T) {
	conn := newConnector()
	if err := Route(context.Background(), nil, conn.connect); err == nil {
		t.Fatal("nil channel accepted")
	}
	if err := Route(context.Background(), newLiveChannel(), nil); err == nil {
		t.Fatal("nil connect accepted")
	}
	ch := &fakeChannel{in: []Message{
		{Text: "a", Metadata: map[string]string{"sender": "+1", "thread": "t1"}},
		{Text: "b", Metadata: map[string]string{"sender": "+2", "thread": "t1"}},
	}, readErr: io.EOF}
	err := Route(nil, ch, conn.connect, WithKey(func(m Message) string { //nolint:staticcheck
		return m.Metadata["thread"]
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := conn.connectedKeys(); len(got) != 1 || got[0] != "t1" {
		t.Fatalf("connects %v", got)
	}
	if got := conn.session("t1", 0).sentTexts(); len(got) != 2 {
		t.Fatalf("sent %v", got)
	}
}

func TestRouteCancel(t *testing.T) {
	conn := newConnector()
	ch := newLiveChannel()
	ctx, cancel := context.WithCancel(context.Background())
	done := runRoute(ctx, ch, conn.connect)
	ch.send("hi", "+1")
	waitFor(t, "reply", func() bool { return len(ch.replies()) == 1 })
	cancel()
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
	if !conn.session("+1", 0).isClosed() {
		t.Fatal("session not closed on cancel")
	}
}

func TestRouteReadError(t *testing.T) {
	conn := newConnector()
	ch := &fakeChannel{in: []Message{{Text: "hi", Metadata: map[string]string{"sender": "+1"}}},
		readErr: errors.New("read fail")}
	if err := Route(context.Background(), ch, conn.connect); err == nil ||
		!strings.Contains(err.Error(), "read fail") {
		t.Fatalf("err %v", err)
	}
	if !conn.session("+1", 0).isClosed() {
		t.Fatal("session not closed on read error")
	}
}

func TestRouteIdleTimeoutReopens(t *testing.T) {
	conn := newConnector()
	ch := newLiveChannel()
	done := runRoute(context.Background(), ch, conn.connect, WithIdleTimeout(30*time.Millisecond))
	ch.send("hi", "+1")
	waitFor(t, "reply", func() bool { return len(ch.replies()) == 1 })
	ch.send("more", "+1") // re-arms the idle timer
	waitFor(t, "second reply", func() bool { return len(ch.replies()) == 2 })
	waitFor(t, "idle close", func() bool { return conn.session("+1", 0).isClosed() })
	ch.send("again", "+1")
	waitFor(t, "third reply", func() bool { return len(ch.replies()) == 3 })
	if got := conn.connectedKeys(); len(got) != 2 {
		t.Fatalf("connects %v", got)
	}
	close(ch.in)
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
	if !conn.session("+1", 1).isClosed() {
		t.Fatal("second session not closed at EOF")
	}
}

func TestRouteIdleDrainsPending(t *testing.T) {
	conn := newConnector()
	conn.make = func(string, int) (Session, error) {
		s := newRouteSession()
		s.reply = func(string) []Event { return nil } // turn stays pending
		return s, nil
	}
	ch := newLiveChannel()
	done := runRoute(context.Background(), ch, conn.connect, WithIdleTimeout(30*time.Millisecond))
	ch.send("hi", "+1")
	waitFor(t, "sent", func() bool {
		return conn.session("+1", 0) != nil &&
			len(conn.session("+1", 0).sentTexts()) == 1
	})
	time.Sleep(80 * time.Millisecond) // idle fires, but the turn is pending
	if conn.session("+1", 0).isClosed() {
		t.Fatal("session closed with a pending turn")
	}
	s := conn.session("+1", 0)
	s.events <- Event{Type: EventAgentMessage, Text: "late"}
	s.events <- Event{Type: EventTurnComplete}
	waitFor(t, "reply", func() bool { return len(ch.replies()) == 1 })
	waitFor(t, "close after drain", func() bool { return s.isClosed() })
	close(ch.in)
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestRouteMaxSessionsEvictsLRU(t *testing.T) {
	conn := newConnector()
	ch := newLiveChannel()
	done := runRoute(context.Background(), ch, conn.connect, WithMaxSessions(2))
	ch.send("a1", "a")
	ch.send("b1", "b")
	waitFor(t, "replies", func() bool { return len(ch.replies()) == 2 })
	ch.send("a2", "a") // a becomes most recently used
	waitFor(t, "replies", func() bool { return len(ch.replies()) == 3 })
	ch.send("c1", "c") // evicts b, the LRU idle session
	waitFor(t, "replies", func() bool { return len(ch.replies()) == 4 })
	if !conn.session("b", 0).isClosed() {
		t.Fatal("LRU session b not evicted")
	}
	if conn.session("a", 0).isClosed() {
		t.Fatal("recent session a evicted")
	}
	conn.mu.Lock()
	maxOpen := conn.maxOpen
	conn.mu.Unlock()
	if maxOpen > 2 {
		t.Fatalf("bound exceeded: %d open", maxOpen)
	}
	close(ch.in)
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestRouteMaxSessionsWaitsForIdle(t *testing.T) {
	conn := newConnector()
	conn.make = func(key string, _ int) (Session, error) {
		s := newRouteSession()
		if key == "a" {
			s.reply = func(string) []Event { return nil }
		}
		return s, nil
	}
	ch := newLiveChannel()
	done := runRoute(context.Background(), ch, conn.connect, WithMaxSessions(1))
	ch.send("a1", "a")
	waitFor(t, "a sent", func() bool {
		return conn.session("a", 0) != nil &&
			len(conn.session("a", 0).sentTexts()) == 1
	})
	ch.send("b1", "b")
	time.Sleep(60 * time.Millisecond)
	if conn.session("b", 0) != nil {
		t.Fatal("b connected while a was busy at the bound")
	}
	s := conn.session("a", 0)
	s.events <- Event{Type: EventAgentMessage, Text: "echo: a1"}
	s.events <- Event{Type: EventTurnComplete}
	waitFor(t, "b reply", func() bool { return len(ch.replies()) == 2 })
	if !s.isClosed() {
		t.Fatal("a not evicted once idle")
	}
	close(ch.in)
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestRouteCancelWhileWaitingForSlot(t *testing.T) {
	conn := newConnector()
	conn.make = func(key string, _ int) (Session, error) {
		s := newRouteSession()
		s.reply = func(string) []Event { return nil }
		return s, nil
	}
	ch := newLiveChannel()
	ctx, cancel := context.WithCancel(context.Background())
	done := runRoute(ctx, ch, conn.connect, WithMaxSessions(1))
	ch.send("a1", "a")
	waitFor(t, "a sent", func() bool {
		return conn.session("a", 0) != nil &&
			len(conn.session("a", 0).sentTexts()) == 1
	})
	ch.send("b1", "b")
	time.Sleep(40 * time.Millisecond)
	cancel()
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
	if conn.session("b", 0) != nil {
		t.Fatal("b connected after cancel")
	}
	if !conn.session("a", 0).isClosed() {
		t.Fatal("a not closed on cancel")
	}
}

func TestRouteSessionErrorReconnects(t *testing.T) {
	conn := newConnector()
	conn.make = func(_ string, n int) (Session, error) {
		s := newRouteSession()
		if n == 0 {
			s.reply = func(string) []Event {
				return []Event{{Type: EventError, Err: errors.New("model fail")}}
			}
		}
		return s, nil
	}
	var reports int
	ch := newLiveChannel()
	done := runRoute(context.Background(), ch, conn.connect, WithRouteEvent(func(_ string, e Event) {
		if e.Type == EventError {
			reports++
		}
	}))
	ch.send("hi", "+1")
	waitFor(t, "close after error", func() bool {
		return conn.session("+1", 0) != nil &&
			conn.session("+1", 0).isClosed()
	})
	ch.send("again", "+1")
	waitFor(t, "reply", func() bool { return len(ch.replies()) == 1 })
	if reports != 1 {
		t.Fatalf("error reported %d times", reports)
	}
	close(ch.in)
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestRouteWriteAndSendErrorsReconnect(t *testing.T) {
	// Write error.
	conn := newConnector()
	ch := newLiveChannel()
	ch.setWriteErr(errors.New("write fail"))
	var reports []string
	done := runRoute(context.Background(), ch, conn.connect, WithRouteEvent(func(key string, e Event) {
		if e.Type == EventError {
			reports = append(reports, e.Err.Error())
		}
	}))
	ch.send("hi", "+1")
	waitFor(t, "close after write error", func() bool {
		return conn.session("+1", 0) != nil &&
			conn.session("+1", 0).isClosed()
	})
	ch.setWriteErr(nil)
	ch.send("again", "+1")
	waitFor(t, "reply", func() bool { return len(ch.replies()) == 1 })
	close(ch.in)
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || !strings.Contains(reports[0], "write fail") {
		t.Fatalf("reports %v", reports)
	}

	// Send error.
	conn2 := newConnector()
	conn2.make = func(_ string, n int) (Session, error) {
		s := newRouteSession()
		if n == 0 {
			s.sendErr = errors.New("send fail")
		}
		return s, nil
	}
	ch2 := newLiveChannel()
	done2 := runRoute(context.Background(), ch2, conn2.connect)
	ch2.send("hi", "+1")
	waitFor(t, "close after send error", func() bool {
		return conn2.session("+1", 0) != nil &&
			conn2.session("+1", 0).isClosed()
	})
	ch2.send("again", "+1")
	waitFor(t, "reply", func() bool { return len(ch2.replies()) == 1 })
	close(ch2.in)
	if err := awaitRoute(t, done2); err != nil {
		t.Fatal(err)
	}
}

func TestRouteSessionClosedExternally(t *testing.T) {
	conn := newConnector()
	ch := newLiveChannel()
	done := runRoute(context.Background(), ch, conn.connect)
	ch.send("hi", "+1")
	waitFor(t, "reply", func() bool { return len(ch.replies()) == 1 })
	_ = conn.session("+1", 0).Close()
	time.Sleep(50 * time.Millisecond) // let Route forget the dead session
	ch.send("again", "+1")
	waitFor(t, "second reply", func() bool { return len(ch.replies()) == 2 })
	if got := conn.connectedKeys(); len(got) != 2 {
		t.Fatalf("connects %v", got)
	}
	close(ch.in)
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestRouteMessageWaitsForClosingSession(t *testing.T) {
	gate := make(chan struct{})
	conn := newConnector()
	conn.make = func(_ string, n int) (Session, error) {
		s := newRouteSession()
		if n == 0 {
			s.closeGate = gate
		}
		return s, nil
	}
	ch := newLiveChannel()
	done := runRoute(context.Background(), ch, conn.connect, WithIdleTimeout(20*time.Millisecond))
	ch.send("hi", "+1")
	waitFor(t, "reply", func() bool { return len(ch.replies()) == 1 })
	<-conn.session("+1", 0).closeEntered // idle close in progress, blocked in Close
	ch.send("again", "+1")
	time.Sleep(40 * time.Millisecond)
	if got := conn.connectedKeys(); len(got) != 1 {
		t.Fatalf("reconnected while previous session closing: %v", got)
	}
	close(gate)
	waitFor(t, "second reply", func() bool { return len(ch.replies()) == 2 })
	close(ch.in)
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestRouteCancelWhileWaitingForClosing(t *testing.T) {
	gate := make(chan struct{})
	conn := newConnector()
	conn.make = func(_ string, n int) (Session, error) {
		s := newRouteSession()
		if n == 0 {
			s.closeGate = gate
		}
		return s, nil
	}
	ch := newLiveChannel()
	ctx, cancel := context.WithCancel(context.Background())
	done := runRoute(ctx, ch, conn.connect, WithIdleTimeout(20*time.Millisecond))
	ch.send("hi", "+1")
	waitFor(t, "reply", func() bool { return len(ch.replies()) == 1 })
	<-conn.session("+1", 0).closeEntered
	ch.send("again", "+1")
	time.Sleep(40 * time.Millisecond)
	cancel()
	time.Sleep(40 * time.Millisecond)
	close(gate) // let the blocked Close finish so shutdown can complete
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
	if got := conn.connectedKeys(); len(got) != 1 {
		t.Fatalf("connects %v", got)
	}
}

func TestRouteCancelWhileEvicting(t *testing.T) {
	gate := make(chan struct{})
	conn := newConnector()
	conn.make = func(key string, _ int) (Session, error) {
		s := newRouteSession()
		if key == "a" {
			s.closeGate = gate
		}
		return s, nil
	}
	ch := newLiveChannel()
	ctx, cancel := context.WithCancel(context.Background())
	done := runRoute(ctx, ch, conn.connect, WithMaxSessions(1))
	ch.send("a1", "a")
	waitFor(t, "reply", func() bool { return len(ch.replies()) == 1 })
	ch.send("b1", "b") // evicts a, waits for its Close
	<-conn.session("a", 0).closeEntered
	cancel()
	time.Sleep(40 * time.Millisecond)
	close(gate)
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
	if conn.session("b", 0) != nil {
		t.Fatal("b connected after cancel")
	}
}

func TestRouteConnectCancelled(t *testing.T) {
	ch := newLiveChannel()
	ctx, cancel := context.WithCancel(context.Background())
	reports := 0
	done := runRoute(ctx, ch, func(ctx context.Context, _ string) (Session, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}, WithRouteEvent(func(_ string, e Event) {
		if e.Type == EventError {
			reports++
		}
	}))
	ch.send("hi", "+1")
	time.Sleep(40 * time.Millisecond)
	cancel()
	if err := awaitRoute(t, done); err != nil {
		t.Fatal(err)
	}
	if reports != 0 {
		t.Fatalf("cancelled connect reported %d times", reports)
	}
}

func TestRouteWithPipeline(t *testing.T) {
	// End to end: per-sender pipeline sessions keep separate
	// memory, so each sender's history holds only their turns.
	p, err := NewPipeline(harness(t, fakeModel{}))
	if err != nil {
		t.Fatal(err)
	}
	ch := &fakeChannel{in: []Message{
		{Text: "one", Metadata: map[string]string{"sender": "+1"}},
		{Text: "two", Metadata: map[string]string{"sender": "+2"}},
	}, readErr: io.EOF}
	err = Route(context.Background(), ch, func(ctx context.Context, key string) (Session, error) {
		return p.Connect(ctx, Config{SessionID: key})
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ch.out) != 2 {
		t.Fatalf("out %+v", ch.out)
	}
}

func TestRoutedChannelDirect(t *testing.T) {
	r := &router{channel: &fakeChannel{}, entries: map[string]*routeEntry{}, changed: make(chan struct{})}
	c := &routedChannel{router: r, changed: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.ReadMessage(ctx); err == nil {
		t.Fatal("cancelled read succeeded")
	}
	c.push(Message{Text: "hi"})
	c.closeInbox()
	c.closeInbox()
	msg, err := c.ReadMessage(context.Background())
	if err != nil || msg.Text != "hi" {
		t.Fatalf("msg %+v err %v", msg, err)
	}
	if _, err := c.ReadMessage(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("err %v", err)
	}
	if err := c.WriteMessage(context.Background(), Message{Text: "out"}); err != nil {
		t.Fatal(err)
	}
	// Stale idle timers and unknown entries are ignored.
	e := &routeEntry{key: "x", done: make(chan struct{}), timerGen: 2}
	r.idleFired(e, 1)
	r.entries["x"] = e
	e.closing = true
	r.idleFired(e, 2)
	delete(r.entries, "x")
	e.closing = false
	r.idleFired(e, 2)
	// Extra turn-complete events do not drive pending negative.
	r.onSessionEvent(e, Event{Type: EventTurnComplete})
	if e.pending != 0 {
		t.Fatalf("pending %d", e.pending)
	}
}
