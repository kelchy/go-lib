package text

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/common"
)

type fakeModel struct {
	err error
	req *agent.Request
}

func (m fakeModel) Complete(_ context.Context, req agent.Request) (agent.Response, error) {
	if m.req != nil {
		*m.req = req
	}
	if m.err != nil {
		return agent.Response{}, m.err
	}
	last := req.Messages[len(req.Messages)-1]
	return agent.Response{
		Message: agent.Message{Content: "echo: " + last.Content},
		Usage:   agent.Usage{InputTokens: 1, OutputTokens: 2},
	}, nil
}

func harness(t *testing.T, model agent.Model) *agent.Harness {
	t.Helper()
	h, err := agent.New(model, agent.WithMemory(agent.NewInMemoryMemory()))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func collect(t *testing.T, s Session, want EventType) []Event {
	t.Helper()
	var got []Event
	timeout := time.After(5 * time.Second)
	for {
		select {
		case e, ok := <-s.Events():
			if !ok {
				return got
			}
			got = append(got, e)
			if e.Type == want {
				return got
			}
		case <-timeout:
			t.Fatalf("timeout waiting %s, got %v", want, got)
		}
	}
}

func TestPipelineSession(t *testing.T) {
	p, err := NewPipeline(harness(t, fakeModel{}), WithPipelineLogger(""))
	if err != nil {
		t.Fatal(err)
	}
	s, err := p.Connect(context.Background(), Config{SessionID: "s1", AgentName: "demo", CaptureContent: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SendText(context.Background(), "  "); err != nil {
		t.Fatal(err)
	}
	if err := s.SendText(nil, "hello"); err != nil { //nolint:staticcheck // nil ctx tolerated
		t.Fatal(err)
	}
	events := collect(t, s, EventTurnComplete)
	if events[0].Type != EventAgentMessage || events[0].Text != "echo: hello" {
		t.Fatalf("events %+v", events)
	}
	if events[1].Usage == nil || events[1].Usage.OutputTokens != 2 {
		t.Fatalf("usage %+v", events[1])
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	collect(t, s, EventClosed)
	if err := s.SendText(context.Background(), "late"); err == nil {
		t.Fatal("closed session accepted text")
	}
}

func TestPipelineErrors(t *testing.T) {
	if _, err := NewPipeline(nil); err == nil {
		t.Fatal("nil harness accepted")
	}
	if _, err := NewPipeline(harness(t, fakeModel{}), WithPipelineLogger("bogus")); err == nil {
		t.Fatal("bogus logger accepted")
	}
	p, _ := NewPipeline(harness(t, fakeModel{err: errors.New("boom")}))
	s, err := p.Connect(nil, Config{}) //nolint:staticcheck // nil ctx tolerated
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.SendText(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	events := collect(t, s, EventError)
	if events[0].Err == nil || !strings.Contains(events[0].Err.Error(), "boom") {
		t.Fatalf("events %+v", events)
	}
}

type fakeChannel struct {
	mu       sync.Mutex
	in       []Message
	out      []Message
	readErr  error
	writeErr error
}

func (c *fakeChannel) ReadMessage(ctx context.Context) (Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.in) > 0 {
		msg := c.in[0]
		c.in = c.in[1:]
		return msg, nil
	}
	if c.readErr != nil {
		return Message{}, c.readErr
	}
	<-ctx.Done()
	return Message{}, ctx.Err()
}

func (c *fakeChannel) WriteMessage(_ context.Context, msg Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writeErr != nil {
		return c.writeErr
	}
	c.out = append(c.out, msg)
	return nil
}

func session(t *testing.T, model agent.Model) Session {
	t.Helper()
	p, err := NewPipeline(harness(t, model))
	if err != nil {
		t.Fatal(err)
	}
	s, err := p.Connect(context.Background(), Config{SessionID: "bridge"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBridge(t *testing.T) {
	s := session(t, fakeModel{})
	defer func() { _ = s.Close() }()
	ch := &fakeChannel{in: []Message{{Text: "hi", Metadata: map[string]string{"sender": "+1"}}}, readErr: io.EOF}
	var seen []Event
	if err := Bridge(context.Background(), ch, s, OnEvent(func(e Event) { seen = append(seen, e) })); err != nil {
		t.Fatal(err)
	}
	if len(ch.out) != 1 || ch.out[0].Text != "echo: hi" {
		t.Fatalf("out %+v seen %v", ch.out, seen)
	}
	// EOF drain still delivers the reply, addressed to its sender.
	if ch.out[0].Metadata["sender"] != "+1" {
		t.Fatalf("reply metadata %+v", ch.out[0].Metadata)
	}
}

func TestBridgeMetadataMultipleSenders(t *testing.T) {
	s := session(t, fakeModel{})
	defer func() { _ = s.Close() }()
	ch := &fakeChannel{in: []Message{
		{Text: "one", Metadata: map[string]string{"sender": "+1", "line": "a"}},
		{Text: "two", Metadata: map[string]string{"sender": "+2", "line": "b"}},
		{Text: "three"},
	}, readErr: io.EOF}
	if err := Bridge(context.Background(), ch, s); err != nil {
		t.Fatal(err)
	}
	if len(ch.out) != 3 {
		t.Fatalf("out %+v", ch.out)
	}
	if ch.out[0].Text != "echo: one" || ch.out[0].Metadata["sender"] != "+1" || ch.out[0].Metadata["line"] != "a" {
		t.Fatalf("reply 0 %+v", ch.out[0])
	}
	if ch.out[1].Text != "echo: two" || ch.out[1].Metadata["sender"] != "+2" || ch.out[1].Metadata["line"] != "b" {
		t.Fatalf("reply 1 %+v", ch.out[1])
	}
	if ch.out[2].Text != "echo: three" || ch.out[2].Metadata != nil {
		t.Fatalf("reply 2 %+v", ch.out[2])
	}
}

func TestBridgeErrors(t *testing.T) {
	s := session(t, fakeModel{})
	defer func() { _ = s.Close() }()
	if err := Bridge(nil, nil, s); err == nil { //nolint:staticcheck
		t.Fatal("nil channel accepted")
	}
	if err := Bridge(context.Background(), &fakeChannel{}, nil); err == nil {
		t.Fatal("nil session accepted")
	}
	ch := &fakeChannel{readErr: errors.New("read fail")}
	if err := Bridge(context.Background(), ch, s); err == nil || !strings.Contains(err.Error(), "read fail") {
		t.Fatalf("err %v", err)
	}
	s2 := session(t, fakeModel{err: errors.New("model fail")})
	defer func() { _ = s2.Close() }()
	ch2 := &fakeChannel{in: []Message{{Text: "hi"}}, readErr: io.EOF}
	if err := Bridge(context.Background(), ch2, s2); err == nil || !strings.Contains(err.Error(), "model fail") {
		t.Fatalf("err %v", err)
	}
	s3 := session(t, fakeModel{})
	defer func() { _ = s3.Close() }()
	ch3 := &fakeChannel{in: []Message{{Text: "hi"}}, readErr: io.EOF, writeErr: errors.New("write fail")}
	if err := Bridge(context.Background(), ch3, s3); err == nil || !strings.Contains(err.Error(), "write fail") {
		t.Fatalf("err %v", err)
	}
}

func TestBridgeSessionClosed(t *testing.T) {
	s := session(t, fakeModel{})
	ch := &fakeChannel{}
	done := make(chan error, 1)
	go func() { done <- Bridge(context.Background(), ch, s) }()
	time.Sleep(50 * time.Millisecond)
	_ = s.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bridge did not end on close")
	}
}

type fakeObserver struct{ spans int }

func (o *fakeObserver) Start(ctx context.Context, _ string, _ ...common.Attr) (context.Context, common.Span) {
	o.spans++
	return ctx, fakeSpan{}
}

func (o *fakeObserver) Histogram(context.Context, string, float64, ...common.Attr) {}

type fakeSpan struct{}

func (fakeSpan) End()                         {}
func (fakeSpan) RecordError(error)            {}
func (fakeSpan) SetAttributes(...common.Attr) {}

func TestObserverAndTruncate(t *testing.T) {
	obs := &fakeObserver{}
	p, _ := NewPipeline(harness(t, fakeModel{}))
	s, err := p.Connect(context.Background(), Config{Observer: obs, AgentName: "a", SessionID: "s", CaptureContent: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.SendText(context.Background(), strings.Repeat("x", 5000)); err != nil {
		t.Fatal(err)
	}
	collect(t, s, EventTurnComplete)
	if obs.spans < 2 {
		t.Fatalf("spans %d", obs.spans)
	}
	if truncate("short") != "short" {
		t.Fatal("truncate short")
	}
}

func TestBridgeSendErrorAndSpan(t *testing.T) {
	s := session(t, fakeModel{})
	_ = s.Close()
	// drain closed event so pumpOut does not race the send error
	collect(t, s, EventClosed)
	ch := &fakeChannel{in: []Message{{Text: "hi"}}, readErr: io.EOF}
	if err := Bridge(context.Background(), ch, s); err == nil {
		t.Fatal("expected send/closed error")
	}
	_, end := sessionSpan(nil, Config{}) //nolint:staticcheck
	end(errors.New("span err"))
	_, end2 := sessionSpan(context.Background(), Config{AgentName: "x"})
	end2(nil)
}

func TestPipelineConfigOverrides(t *testing.T) {
	var req agent.Request
	h, err := agent.New(fakeModel{req: &req},
		agent.WithSystemPrompt("harness prompt"),
		agent.WithTools(agent.FuncTool{ToolName: "harness_tool",
			Fn: func(context.Context, json.RawMessage) (string, error) { return "", nil }}),
	)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := NewPipeline(h)
	memory := agent.NewInMemoryMemory()
	s, err := p.Connect(context.Background(), Config{
		Instructions: "session prompt",
		Tools:        []agent.Tool{},
		Approval: func(context.Context, agent.ToolCall) (bool, error) {
			return false, nil
		},
		Memory: memory, SessionID: "s1", AgentName: "demo",
		CaptureContent: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.SendText(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	collect(t, s, EventTurnComplete)
	if req.System != "session prompt" || len(req.Tools) != 0 {
		t.Fatalf("override request %+v", req)
	}
	if saved, _ := memory.Load(context.Background(), "s1"); len(saved) != 2 {
		t.Fatalf("session memory %v", saved)
	}
	// Invalid override tools fail Connect instead of being ignored.
	bad := agent.FuncTool{Fn: func(context.Context, json.RawMessage) (string, error) { return "", nil }}
	if _, err := p.Connect(context.Background(), Config{
		Tools: []agent.Tool{bad},
	}); err == nil {
		t.Fatal("unnamed override tool accepted")
	}
}

func TestBridgeBlankMessage(t *testing.T) {
	s := session(t, fakeModel{})
	defer func() { _ = s.Close() }()
	ch := &fakeChannel{
		in:      []Message{{Text: "  "}, {Text: "hi"}, {Text: ""}},
		readErr: io.EOF,
	}
	if err := Bridge(context.Background(), ch, s); err != nil {
		t.Fatal(err)
	}
	if len(ch.out) != 1 || ch.out[0].Text != "echo: hi" {
		t.Fatalf("out %+v", ch.out)
	}
}

func TestSendTextQueueFullClosed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &pipelineSession{queue: make(chan turn, 1), ctx: ctx}
	s.queue <- turn{text: "full"}
	if err := s.SendText(context.Background(), "hi"); err == nil {
		t.Fatal("send on closed full queue accepted")
	}
}
