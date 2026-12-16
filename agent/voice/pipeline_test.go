package voice

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kelchy/go-lib/agent"
)

type fakeSTTStream struct {
	transcripts chan Transcript
	audio       [][]byte
	closed      bool
}

func (s *fakeSTTStream) SendAudio(_ context.Context, audio []byte) error {
	s.audio = append(s.audio, audio)
	return nil
}
func (s *fakeSTTStream) Transcripts() <-chan Transcript { return s.transcripts }
func (s *fakeSTTStream) Close() error {
	if !s.closed {
		s.closed = true
		close(s.transcripts)
	}
	return nil
}

type fakeSTT struct {
	stream *fakeSTTStream
	err    error
}

func (f fakeSTT) Start(context.Context, Format, string) (STTStream, error) {
	return f.stream, f.err
}

type fakeTTS struct {
	mu     sync.Mutex
	err    error
	block  bool
	spoken []string
}

func (f *fakeTTS) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.spoken)
}

func (f *fakeTTS) Synthesize(ctx context.Context, text string, _ Format, _ string) ([]byte, error) {
	f.mu.Lock()
	f.spoken = append(f.spoken, text)
	f.mu.Unlock()
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.err != nil {
		return nil, f.err
	}
	return []byte("audio:" + text), nil
}

type fakeModel struct {
	reply string
	err   error
	req   *agent.Request
}

func (m fakeModel) Complete(_ context.Context, req agent.Request) (agent.Response, error) {
	if m.req != nil {
		*m.req = req
	}
	if m.err != nil {
		return agent.Response{}, m.err
	}
	return agent.Response{Message: agent.Message{Role: agent.RoleAssistant, Content: m.reply},
		Usage: agent.Usage{InputTokens: 3, OutputTokens: 5}}, nil
}

func collect(t *testing.T, session Session, want EventType) []Event {
	t.Helper()
	var events []Event
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-session.Events():
			if !ok {
				return events
			}
			events = append(events, event)
			if event.Type == want {
				return events
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s, got %v", want, events)
		}
	}
}

func TestPipeline(t *testing.T) {
	harness, _ := agent.New(fakeModel{reply: "Hello there. How can I help?"})
	stream := &fakeSTTStream{transcripts: make(chan Transcript, 4)}
	tts := &fakeTTS{}
	pipeline, err := NewPipeline(harness, fakeSTT{stream: stream}, tts)
	if err != nil {
		t.Fatal(err)
	}
	session, err := pipeline.Connect(context.Background(), Config{SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if session.InputFormat() != PCM16Format(16000) || session.OutputFormat() != PCM16Format(24000) {
		t.Fatal("default formats")
	}
	if err := session.SendAudio(context.Background(), []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	stream.transcripts <- Transcript{Text: "hel"}
	stream.transcripts <- Transcript{Text: "hello", Final: true}
	events := collect(t, session, EventTurnComplete)
	var audio, transcripts int
	for _, e := range events {
		switch e.Type {
		case EventAudio:
			audio++
		case EventUserTranscript, EventAgentTranscript:
			transcripts++
		case EventTurnComplete:
			if e.Usage == nil || e.Usage.OutputTokens != 5 {
				t.Fatalf("usage %+v", e.Usage)
			}
		}
	}
	if audio != 2 || transcripts != 3 || tts.count() != 2 {
		t.Fatalf("audio %d transcripts %d spoken %v", audio, transcripts, tts.spoken)
	}
	// Blank final transcript is ignored; SendText answers.
	stream.transcripts <- Transcript{Text: "  ", Final: true}
	if err := session.SendText(context.Background(), "again"); err != nil {
		t.Fatal(err)
	}
	collect(t, session, EventTurnComplete)
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil { // idempotent
		t.Fatal(err)
	}
	collect(t, session, EventClosed)
}

func TestPipelineErrors(t *testing.T) {
	harness, _ := agent.New(fakeModel{reply: "hi"})
	if _, err := NewPipeline(nil, fakeSTT{}, &fakeTTS{}); err == nil {
		t.Fatal("nil harness")
	}
	if _, err := NewPipeline(harness, nil, &fakeTTS{}); err == nil {
		t.Fatal("nil stt")
	}
	if _, err := NewPipeline(harness, fakeSTT{}, nil); err == nil {
		t.Fatal("nil tts")
	}
	if _, err := NewPipeline(harness, fakeSTT{}, &fakeTTS{},
		WithPipelineLogger("bogus")); err == nil {
		t.Fatal("bad logger")
	}
	pipeline, _ := NewPipeline(harness, fakeSTT{err: errors.New("stt down")}, &fakeTTS{})
	if _, err := pipeline.Connect(context.Background(), Config{}); err == nil {
		t.Fatal("stt start error")
	}
	if _, err := pipeline.Connect(nil, Config{InputFormat: Format{Encoding: "x"}}); err == nil { //nolint:staticcheck // nil ctx is part of the API contract
		t.Fatal("bad config")
	}
	// Model error surfaces as EventError.
	broken, _ := agent.New(fakeModel{err: errors.New("model down")})
	stream := &fakeSTTStream{transcripts: make(chan Transcript, 1)}
	p2, _ := NewPipeline(broken, fakeSTT{stream: stream}, &fakeTTS{})
	s2, _ := p2.Connect(context.Background(), Config{})
	stream.transcripts <- Transcript{Text: "hello", Final: true}
	events := collect(t, s2, EventError)
	if events[len(events)-1].Err == nil {
		t.Fatal("model error event")
	}
	_ = s2.Close()
	// TTS error surfaces as EventError.
	stream3 := &fakeSTTStream{transcripts: make(chan Transcript, 1)}
	p3, _ := NewPipeline(harness, fakeSTT{stream: stream3},
		&fakeTTS{err: errors.New("tts down")})
	s3, _ := p3.Connect(context.Background(),
		Config{InputFormat: MuLawFormat(), OutputFormat: MuLawFormat()})
	if s3.InputFormat() != MuLawFormat() {
		t.Fatal("custom formats")
	}
	stream3.transcripts <- Transcript{Text: "hello", Final: true}
	collect(t, s3, EventError)
	_ = s3.Close()
}

func TestPipelineInterrupt(t *testing.T) {
	harness, _ := agent.New(fakeModel{reply: "A long answer."})
	stream := &fakeSTTStream{transcripts: make(chan Transcript, 2)}
	tts := &fakeTTS{block: true}
	pipeline, _ := NewPipeline(harness, fakeSTT{stream: stream}, tts)
	session, _ := pipeline.Connect(context.Background(), Config{})
	// Interrupt with nothing speaking is a no-op.
	if err := session.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	stream.transcripts <- Transcript{Text: "hello", Final: true}
	// Wait until TTS is speaking, then barge in with a partial.
	deadline := time.Now().Add(5 * time.Second)
	for tts.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	stream.transcripts <- Transcript{Text: "wait"}
	events := collect(t, session, EventInterrupted)
	found := false
	for _, e := range events {
		if e.Type == EventInterrupted {
			found = true
		}
	}
	if !found {
		t.Fatal("no interrupted event")
	}
	_ = session.Close()
}

func TestSplitSentences(t *testing.T) {
	got := splitSentences("One. Two! Three?\nFour without stop")
	if len(got) != 4 || got[3] != "Four without stop" {
		t.Fatalf("sentences %q", got)
	}
	if splitSentences("   ") != nil {
		t.Fatal("blank")
	}
	if !strings.Contains(splitSentences("Only one")[0], "Only") {
		t.Fatal("single")
	}
}

func TestPipelineStreamEnds(t *testing.T) {
	harness, _ := agent.New(fakeModel{reply: "hi"})
	stream := &fakeSTTStream{transcripts: make(chan Transcript)}
	pipeline, _ := NewPipeline(harness, fakeSTT{stream: stream}, &fakeTTS{})
	session, _ := pipeline.Connect(context.Background(), Config{})
	close(stream.transcripts)
	collect(t, session, EventClosed)
}

func TestPipelineConfigOverrides(t *testing.T) {
	var req agent.Request
	harness, _ := agent.New(fakeModel{reply: "hi", req: &req},
		agent.WithSystemPrompt("harness prompt"),
		agent.WithTools(echoTool()),
	)
	stream := &fakeSTTStream{transcripts: make(chan Transcript, 1)}
	pipeline, _ := NewPipeline(harness, fakeSTT{stream: stream}, &fakeTTS{})
	memory := agent.NewInMemoryMemory()
	session, err := pipeline.Connect(context.Background(), Config{
		Instructions: "session prompt",
		Tools:        []agent.Tool{},
		Approval: func(context.Context, agent.ToolCall) (bool, error) {
			return false, nil
		},
		Memory: memory, SessionID: "s1", AgentName: "demo", Observer: noopObserver{},
		CaptureContent: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	if err := session.SendText(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	collect(t, session, EventTurnComplete)
	if req.System != "session prompt" || len(req.Tools) != 0 {
		t.Fatalf("override request %+v", req)
	}
	if saved, _ := memory.Load(context.Background(), "s1"); len(saved) != 2 {
		t.Fatalf("pipeline memory %v", saved)
	}
	// Invalid overrides and memory without a session ID fail Connect.
	if _, err := pipeline.Connect(context.Background(), Config{
		Tools: []agent.Tool{echoTool(), echoTool()},
	}); err == nil {
		t.Fatal("duplicate override tools accepted")
	}
	if _, err := pipeline.Connect(context.Background(), Config{
		Memory: memory,
	}); err == nil {
		t.Fatal("memory without session id accepted")
	}
}
