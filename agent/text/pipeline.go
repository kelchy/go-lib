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

// Connect starts one pipeline conversation. Config fields that
// are set override the harness for this session only; see Config.
func (p *Pipeline) Connect(ctx context.Context, cfg Config) (Session, error) {
	harness, err := sessionHarness(p.harness, cfg)
	if err != nil {
		p.log.Error("AGENT_TEXT_CONNECT", err)
		return nil, err
	}
	spanCtx, endSpan := sessionSpan(ctx, cfg)
	s := &pipelineSession{
		pipeline: p, harness: harness, cfg: cfg,
		events: make(chan Event, 64), queue: make(chan turn, 64), endSpan: endSpan,
	}
	s.ctx, s.cancel = context.WithCancel(spanCtx)
	go s.run()
	p.log.Out("AGENT_TEXT_CONNECT", "pipeline session started")
	return s, nil
}

type turn struct {
	ctx  context.Context
	text string
}

type pipelineSession struct {
	pipeline *Pipeline
	harness  *agent.Harness
	cfg      Config
	events   chan Event
	queue    chan turn // FIFO: turns run in SendText order
	endSpan  func(error)

	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	closed bool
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
	select {
	case s.queue <- turn{ctx: ctx, text: text}:
		return nil
	case <-s.ctx.Done():
		return errors.New("text session closed")
	}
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
	for {
		select {
		case <-s.ctx.Done():
			s.endSpan(nil)
			s.events <- Event{Type: EventClosed}
			close(s.events)
			return
		case t := <-s.queue:
			s.respond(t.ctx, t.text)
		}
	}
}

// respond runs one harness turn and emits the reply. The turn
// runs under the session context, so its spans parent to the
// session's invoke_agent span; cancelling the SendText context
// still cancels the turn.
func (s *pipelineSession) respond(sendCtx context.Context, input string) {
	ctx, cancel := context.WithCancel(s.ctx)
	stop := context.AfterFunc(sendCtx, cancel)
	defer stop()
	defer cancel()
	if s.cfg.CaptureContent {
		_, span := s.cfg.observer().Start(ctx, "text_turn",
			common.StringAttr("gen_ai.input.messages", truncate(input)))
		defer span.End()
	}
	result, err := s.harness.RunSession(ctx, s.cfg.SessionID, input)
	if err != nil {
		if ctx.Err() == nil {
			s.pipeline.log.Error("AGENT_TEXT_TURN", err)
			s.emit(Event{Type: EventError, Err: err})
		}
		return
	}
	s.emit(Event{Type: EventAgentMessage, Text: result.Text, ctx: s.ctx})
	usage := result.Usage
	s.emit(Event{Type: EventTurnComplete, Usage: &usage})
}

// sessionHarness clones harness with the Config overrides that are
// set, or returns it unchanged when none are.
func sessionHarness(harness *agent.Harness, cfg Config) (*agent.Harness, error) {
	var opts []agent.Option
	if cfg.Instructions != "" {
		opts = append(opts, agent.WithSystemPrompt(cfg.Instructions))
	}
	if cfg.Tools != nil {
		opts = append(opts, agent.WithToolSet(cfg.Tools...))
	}
	if cfg.Approval != nil {
		opts = append(opts, agent.WithApproval(cfg.Approval))
	}
	if cfg.Memory != nil {
		opts = append(opts, agent.WithMemory(cfg.Memory))
	}
	if cfg.Observer != nil {
		opts = append(opts, agent.WithObserver(cfg.Observer))
	}
	if cfg.AgentName != "" {
		opts = append(opts, agent.WithAgentName(cfg.AgentName))
	}
	if cfg.CaptureContent {
		opts = append(opts, agent.WithCaptureContent(true))
	}
	if len(opts) == 0 {
		return harness, nil
	}
	return harness.With(opts...)
}
