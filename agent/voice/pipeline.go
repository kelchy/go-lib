package voice

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/log"
)

// Transcript is one speech-recognition result. Final marks a complete
// utterance the agent should answer; partials are for display and
// barge-in.
type Transcript struct {
	Text  string
	Final bool
}

// STTStream is one streaming recognition session.
type STTStream interface {
	SendAudio(ctx context.Context, audio []byte) error
	Transcripts() <-chan Transcript
	Close() error
}

// STT is a streaming speech-to-text provider. The project plugs in a
// frontier model; the pipeline owns turn-taking.
type STT interface {
	Start(ctx context.Context, format Format, language string) (STTStream, error)
}

// TTS is a text-to-speech provider: synthesise one sentence of text
// into audio in format. Sentence-at-a-time keeps first-audio latency
// low; ctx cancellation is barge-in.
type TTS interface {
	Synthesize(ctx context.Context, text string, format Format, voice string) ([]byte, error)
}

// Pipeline is the cascaded voice mode: STT -> text harness -> TTS. It
// keeps any text model (for example the Anthropic connector) usable
// for voice, with the harness's tools, memory, approval and observer
// unchanged. Construct once, Connect per conversation.
type Pipeline struct {
	harness *agent.Harness
	stt     STT
	tts     TTS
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
func NewPipeline(harness *agent.Harness, stt STT, tts TTS, opts ...PipelineOption) (*Pipeline, error) {
	cfg := pipelineConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	l, err := log.New(cfg.logType)
	if err != nil {
		return nil, err
	}
	if harness == nil || stt == nil || tts == nil {
		err = errors.New("voice pipeline requires harness, stt and tts")
		l.Error("AGENT_VOICE_NEW", err)
		return nil, err
	}
	return &Pipeline{harness: harness, stt: stt, tts: tts, log: l}, nil
}

// Connect starts one pipeline conversation. Config fields that are
// set override the harness for this session only — Instructions,
// Tools, Approval, Memory, Observer, AgentName and CaptureContent
// clone the harness (see agent.Harness.With); unset fields keep the
// harness's own. Voice, Language, formats and SessionID apply as
// they do on a realtime session.
func (p *Pipeline) Connect(ctx context.Context, cfg Config) (Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	harness, err := sessionHarness(p.harness, cfg)
	if err != nil {
		p.log.Error("AGENT_VOICE_CONNECT", err)
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		p.log.Error("AGENT_VOICE_CONNECT", err)
		return nil, err
	}
	input := cfg.InputFormat
	if input == (Format{}) {
		input = PCM16Format(16000)
	}
	output := cfg.OutputFormat
	if output == (Format{}) {
		output = PCM16Format(24000)
	}
	stream, err := p.stt.Start(ctx, input, cfg.Language)
	if err != nil {
		p.log.Error("AGENT_VOICE_CONNECT", err)
		return nil, err
	}
	spanCtx, endSpan := SessionSpan(ctx, cfg, "pipeline", "")
	s := &pipelineSession{
		pipeline: p, harness: harness, cfg: cfg, stream: stream,
		input: input, output: output,
		events: make(chan Event, 64), endSpan: endSpan,
	}
	s.ctx, s.cancel = context.WithCancel(spanCtx)
	go s.run()
	p.log.Out("AGENT_VOICE_CONNECT", "pipeline session started")
	return s, nil
}

type pipelineSession struct {
	pipeline *Pipeline
	harness  *agent.Harness
	cfg      Config
	stream   STTStream
	input    Format
	output   Format
	events   chan Event
	endSpan  func(error)

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	speaking context.CancelFunc // cancels current TTS turn
	closed   bool
	turnMu   sync.Mutex // serialises spoken turns
	turns    sync.WaitGroup
}

func (s *pipelineSession) InputFormat() Format  { return s.input }
func (s *pipelineSession) OutputFormat() Format { return s.output }
func (s *pipelineSession) Events() <-chan Event { return s.events }
func (s *pipelineSession) SendAudio(ctx context.Context, audio []byte) error {
	return s.stream.SendAudio(ctx, audio)
}

func (s *pipelineSession) SendText(ctx context.Context, text string) error {
	s.turns.Add(1)
	go func() {
		defer s.turns.Done()
		s.respond(ctx, text)
	}()
	return nil
}

// Interrupt cancels the agent's current spoken turn, if any.
func (s *pipelineSession) Interrupt(ctx context.Context) error {
	s.mu.Lock()
	cancel := s.speaking
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		s.emit(Event{Type: EventInterrupted})
	}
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
	return s.stream.Close()
}

func (s *pipelineSession) emit(event Event) {
	select {
	case s.events <- event:
	case <-s.ctx.Done():
	}
}

func (s *pipelineSession) run() {
	defer func() {
		s.turns.Wait()
		s.endSpan(nil)
		s.events <- Event{Type: EventClosed}
		close(s.events)
	}()
	for {
		select {
		case <-s.ctx.Done():
			return
		case transcript, ok := <-s.stream.Transcripts():
			if !ok {
				return
			}
			s.emit(Event{Type: EventUserTranscript, Text: transcript.Text, Final: transcript.Final})
			if !transcript.Final {
				// Caller started speaking over the agent.
				_ = s.Interrupt(s.ctx)
				continue
			}
			if strings.TrimSpace(transcript.Text) != "" {
				s.turns.Add(1)
				go func(text string) {
					defer s.turns.Done()
					s.respond(s.ctx, text)
				}(transcript.Text)
			}
		}
	}
}

// respond runs one harness turn and speaks it sentence by sentence.
func (s *pipelineSession) respond(ctx context.Context, input string) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	turnCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.speaking = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		s.speaking = nil
		s.mu.Unlock()
	}()

	result, err := s.harness.RunSession(turnCtx, s.cfg.SessionID, input)
	if err != nil {
		if turnCtx.Err() == nil {
			s.pipeline.log.Error("AGENT_VOICE_TURN", err)
			s.emit(Event{Type: EventError, Err: err})
		}
		return
	}
	s.emit(Event{Type: EventAgentTranscript, Text: result.Text, Final: true})
	for _, sentence := range splitSentences(result.Text) {
		audio, err := s.pipeline.tts.Synthesize(turnCtx, sentence, s.output, s.cfg.Voice)
		if err != nil {
			if turnCtx.Err() == nil {
				s.pipeline.log.Error("AGENT_VOICE_TTS", err)
				s.emit(Event{Type: EventError, Err: err})
			}
			return
		}
		s.emit(Event{Type: EventAudio, Audio: audio})
	}
	usage := result.Usage
	s.emit(Event{Type: EventTurnComplete, Usage: &usage})
}

func splitSentences(text string) []string {
	var sentences []string
	start := 0
	for i, r := range text {
		if r == '.' || r == '!' || r == '?' || r == '\n' {
			if sentence := strings.TrimSpace(text[start : i+1]); sentence != "" {
				sentences = append(sentences, sentence)
			}
			start = i + 1
		}
	}
	if rest := strings.TrimSpace(text[start:]); rest != "" {
		sentences = append(sentences, rest)
	}
	return sentences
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
