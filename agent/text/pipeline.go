package text

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/common"
	"github.com/kelchy/go-lib/log"
)

// Pipeline is the harness-backed text mode: inbound message ->
// harness turn -> reply event. Any text model behind the harness
// works, with its tools, memory, approval and observer unchanged.
// Construct once, Connect per conversation.
type Pipeline struct {
	harness *agent.Harness
	log     log.Log
}

// PipelineOption configures a Pipeline.
type PipelineOption func(*pipelineConfig)

type pipelineConfig struct{ logType string }

// WithPipelineLogger changes the logger mode.
func WithPipelineLogger(logType string) PipelineOption {
	return func(c *pipelineConfig) { c.logType = logType }
}

// NewPipeline builds a pipeline over an existing harness.
func NewPipeline(harness *agent.Harness, opts ...PipelineOption) (*Pipeline, error) {
	cfg := pipelineConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	l, err := log.New(cfg.logType)
	if err != nil {
		return nil, err
	}
	if harness == nil {
		err = errors.New("text pipeline requires harness")
		l.Error("AGENT_TEXT_NEW", err)
		return nil, err
	}
	return &Pipeline{harness: harness, log: l}, nil
}

// Connect starts one pipeline conversation. Config.Instructions,
// Tools, Approval and Memory are ignored — the harness already
// carries them; Observer, CaptureContent, AgentName and SessionID
// apply.
func (p *Pipeline) Connect(ctx context.Context, cfg Config) (Session, error) {
	spanCtx, endSpan := sessionSpan(ctx, cfg)
	s := &pipelineSession{
		pipeline: p, cfg: cfg,
		events: make(chan Event, 64), endSpan: endSpan,
	}
	s.ctx, s.cancel = context.WithCancel(spanCtx)
	go s.run()
	p.log.Out("AGENT_TEXT_CONNECT", "pipeline session started")
	return s, nil
}

type pipelineSession struct {
	pipeline *Pipeline
	cfg      Config
	events   chan Event
	endSpan  func(error)

	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	closed bool
	turnMu sync.Mutex // serialises turns
	turns  sync.WaitGroup
}

func (s *pipelineSession) Events() <-chan Event { return s.events }

// SendText queues one user turn; the reply arrives on Events.
// Blank text is ignored. Sending on a closed session is an error.
func (s *pipelineSession) SendText(ctx context.Context, text string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return errors.New("text session closed")
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}
	s.turns.Add(1)
	go func() {
		defer s.turns.Done()
		s.respond(ctx, text)
	}()
	return nil
}

func (s *pipelineSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	return nil
}

func (s *pipelineSession) emit(event Event) {
	select {
	case s.events <- event:
	case <-s.ctx.Done():
	}
}

func (s *pipelineSession) run() {
	<-s.ctx.Done()
	s.turns.Wait()
	s.endSpan(nil)
	s.events <- Event{Type: EventClosed}
	close(s.events)
}

// respond runs one harness turn and emits the reply.
func (s *pipelineSession) respond(ctx context.Context, input string) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.cfg.CaptureContent {
		_, span := s.cfg.observer().Start(ctx, "text_turn",
			common.StringAttr("gen_ai.input.messages", truncate(input)))
		defer span.End()
	}
	result, err := s.pipeline.harness.RunSession(ctx, s.cfg.SessionID, input)
	if err != nil {
		if ctx.Err() == nil {
			s.pipeline.log.Error("AGENT_TEXT_TURN", err)
			s.emit(Event{Type: EventError, Err: err})
		}
		return
	}
	s.emit(Event{Type: EventAgentMessage, Text: result.Text})
	usage := result.Usage
	s.emit(Event{Type: EventTurnComplete, Usage: &usage})
}
