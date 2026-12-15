// Package realtime is the shared implementation behind the OpenAI
// Realtime and Grok realtime voice connectors. Both providers speak
// the same JSON-event WebSocket protocol with base64 audio; they
// differ in endpoint, credentials, model names and the exact
// session.update shape, which Flavor captures. It is internal: the
// public surface is agent/openai/voice and agent/grok/voice.
package realtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/coder/websocket"
	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/agent/voice"
	"github.com/kelchy/go-lib/log"
)

// Flavor selects provider-specific session configuration.
type Flavor int

const (
	OpenAI Flavor = iota
	Grok
)

// Provider describes one realtime provider for the wrappers.
type Provider struct {
	Name         string // span/log identity, for example "openai"
	DefaultModel string // model used when New's model is empty
	Endpoint     string
	EnvKeys      []string // api key environment fallbacks, in order
	Flavor       Flavor
	LogScope     string // for example AGENT_VOICE_OPENAI
}

// Client is a realtime voice connector.
type Client struct {
	provider   Provider
	apiKey     string
	model      string
	endpoint   string
	httpClient *http.Client
	log        log.Log
}

type config struct {
	endpoint   string
	httpClient *http.Client
	logType    string
}

// Option configures a Client at construction.
type Option func(*config)

// WithBaseURL overrides the WebSocket endpoint (proxies, tests).
func WithBaseURL(url string) Option {
	return func(c *config) { c.endpoint = url }
}

// WithHTTPClient uses a custom HTTP client for the handshake.
func WithHTTPClient(client *http.Client) Option {
	return func(c *config) { c.httpClient = client }
}

// WithLogger changes the logger mode.
func WithLogger(logType string) Option {
	return func(c *config) { c.logType = logType }
}

// New constructs a connector for provider and model. An empty model
// uses provider.DefaultModel; an empty apiKey falls back to the
// provider's environment variables.
func New(provider Provider, apiKey, model string, opts ...Option) (*Client, error) {
	cfg := config{endpoint: provider.Endpoint}
	for _, opt := range opts {
		opt(&cfg)
	}
	l, err := log.New(cfg.logType)
	if err != nil {
		return nil, err
	}
	if apiKey == "" {
		for _, key := range provider.EnvKeys {
			if apiKey = os.Getenv(key); apiKey != "" {
				break
			}
		}
	}
	if apiKey == "" {
		err = fmt.Errorf("%s api key must not be empty", provider.Name)
		l.Error(provider.LogScope+"_NEW", err)
		return nil, err
	}
	if strings.TrimSpace(model) == "" {
		model = provider.DefaultModel
	}
	return &Client{
		provider: provider, apiKey: apiKey, model: model,
		endpoint: cfg.endpoint, httpClient: cfg.httpClient, log: l,
	}, nil
}

// Model returns the configured model name.
func (c *Client) Model() string { return c.model }

// wireFormat is PCM16 24 kHz both ways, the format both providers
// accept; Config formats convert at the edges.
var wireFormat = voice.PCM16Format(24000)

// Connect opens one realtime session, sends session.update, and waits
// for the provider to confirm it before returning.
func (c *Client) Connect(ctx context.Context, cfg voice.Config) (voice.Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := cfg.Validate(); err != nil {
		c.log.Error(c.provider.LogScope+"_CONNECT", err)
		return nil, err
	}
	memory, instructions, err := voice.StartMemory(ctx, cfg, c.log)
	if err != nil {
		c.log.Error(c.provider.LogScope+"_CONNECT", err)
		return nil, err
	}
	cfg.Instructions = instructions
	url := c.endpoint
	if !strings.Contains(url, "model=") {
		separator := "?"
		if strings.Contains(url, "?") {
			separator = "&"
		}
		url += separator + "model=" + c.model
	}
	header := http.Header{"Authorization": []string{"Bearer " + c.apiKey}}
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPClient: c.httpClient, HTTPHeader: header,
	})
	if err != nil {
		c.log.Error(c.provider.LogScope+"_CONNECT", err)
		return nil, err
	}
	conn.SetReadLimit(16 << 20)

	input := cfg.InputFormat
	if input == (voice.Format{}) {
		input = wireFormat
	}
	output := cfg.OutputFormat
	if output == (voice.Format{}) {
		output = wireFormat
	}
	spanCtx, endSpan := voice.SessionSpan(ctx, cfg, c.provider.Name, c.model)
	s := &connSession{
		client: c, cfg: cfg, memory: memory, conn: conn, input: input, output: output,
		events: make(chan voice.Event, 64), endSpan: endSpan,
		ready: make(chan error, 1),
	}
	s.ctx, s.cancel = context.WithCancel(spanCtx)
	go s.readLoop()
	if err := s.write(ctx, c.sessionUpdate(cfg)); err != nil {
		_ = s.Close()
		c.log.Error(c.provider.LogScope+"_CONNECT", err)
		return nil, err
	}
	select {
	case err := <-s.ready:
		if err != nil {
			_ = s.Close()
			return nil, err
		}
	case <-ctx.Done():
		_ = s.Close()
		return nil, ctx.Err()
	}
	c.log.Out(c.provider.LogScope+"_CONNECT", "session started model="+c.model)
	return s, nil
}

func (c *Client) sessionUpdate(cfg voice.Config) map[string]interface{} {
	tools := []map[string]interface{}{}
	if specs, _ := voice.ToolSpecs(cfg.Tools); len(specs) > 0 {
		for _, spec := range specs {
			tools = append(tools, map[string]interface{}{
				"type": "function", "name": spec.Name,
				"description": spec.Description,
				"parameters":  json.RawMessage(spec.Schema),
			})
		}
	}
	format := map[string]interface{}{"type": "audio/pcm", "rate": 24000}
	var session map[string]interface{}
	if c.provider.Flavor == Grok {
		input := map[string]interface{}{"format": format}
		if cfg.Language != "" {
			input["transcription"] = map[string]interface{}{"language_hint": cfg.Language}
		}
		session = map[string]interface{}{
			"instructions":   cfg.Instructions,
			"turn_detection": map[string]interface{}{"type": "server_vad"},
			"audio": map[string]interface{}{
				"input":  input,
				"output": map[string]interface{}{"format": format},
			},
			"tools": tools,
		}
		if cfg.Voice != "" {
			session["voice"] = cfg.Voice
		}
	} else {
		transcription := map[string]interface{}{"model": "gpt-4o-mini-transcribe"}
		if cfg.Language != "" {
			transcription["language"] = languageCode(cfg.Language)
		}
		output := map[string]interface{}{"format": format}
		if cfg.Voice != "" {
			output["voice"] = cfg.Voice
		}
		session = map[string]interface{}{
			"type":              "realtime",
			"model":             c.model,
			"instructions":      cfg.Instructions,
			"output_modalities": []string{"audio"},
			"audio": map[string]interface{}{
				"input": map[string]interface{}{
					"format":        format,
					"transcription": transcription,
					"turn_detection": map[string]interface{}{
						"type": "server_vad", "interrupt_response": true,
					},
				},
				"output": output,
			},
			"tools":       tools,
			"tool_choice": "auto",
		}
	}
	return map[string]interface{}{"type": "session.update", "session": session}
}

// languageCode reduces a BCP-47 tag to the ISO-639-1 code the
// transcription config expects.
func languageCode(tag string) string {
	if i := strings.Index(tag, "-"); i > 0 {
		return tag[:i]
	}
	return tag
}

type connSession struct {
	client *Client
	cfg    voice.Config
	memory *voice.TranscriptMemory
	conn   *websocket.Conn
	input  voice.Format
	output voice.Format
	events chan voice.Event
	ready  chan error

	ctx     context.Context
	cancel  context.CancelFunc
	endSpan func(error)

	writeMu   sync.Mutex
	mu        sync.Mutex
	closed    bool
	agentText strings.Builder
	seenCalls map[string]bool
	started   bool
}

func (s *connSession) InputFormat() voice.Format  { return s.input }
func (s *connSession) OutputFormat() voice.Format { return s.output }
func (s *connSession) Events() <-chan voice.Event { return s.events }

func (s *connSession) write(ctx context.Context, message interface{}) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.conn.Write(ctx, websocket.MessageText, data)
}

func (s *connSession) SendAudio(ctx context.Context, audio []byte) error {
	converted, err := voice.Convert(audio, s.input, wireFormat)
	if err != nil {
		return err
	}
	return s.write(ctx, map[string]interface{}{
		"type":  "input_audio_buffer.append",
		"audio": base64.StdEncoding.EncodeToString(converted),
	})
}

func (s *connSession) SendText(ctx context.Context, text string) error {
	if err := s.write(ctx, map[string]interface{}{
		"type": "conversation.item.create",
		"item": map[string]interface{}{
			"type": "message", "role": "user",
			"content": []map[string]interface{}{{"type": "input_text", "text": text}},
		},
	}); err != nil {
		return err
	}
	return s.write(ctx, map[string]interface{}{"type": "response.create"})
}

// Interrupt cancels the in-flight response and asks local playback to
// flush.
func (s *connSession) Interrupt(ctx context.Context) error {
	err := s.write(ctx, map[string]interface{}{"type": "response.cancel"})
	s.emit(voice.Event{Type: voice.EventInterrupted})
	return err
}

func (s *connSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	return s.conn.Close(websocket.StatusNormalClosure, "")
}

func (s *connSession) emit(event voice.Event) {
	select {
	case s.events <- event:
	case <-s.ctx.Done():
	}
}

type serverEvent struct {
	Type       string `json:"type"`
	Delta      string `json:"delta"`
	Transcript string `json:"transcript"`
	Name       string `json:"name"`
	CallID     string `json:"call_id"`
	Arguments  string `json:"arguments"`
	Digit      string `json:"digit"`
	Item       *struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		CallID    string `json:"call_id"`
		Arguments string `json:"arguments"`
	} `json:"item"`
	Response *struct {
		Usage *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	} `json:"response"`
	Error *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
}

func (s *connSession) readLoop() {
	var loopErr error
	defer func() {
		s.endSpan(loopErr)
		select {
		case s.ready <- errors.New(s.client.provider.Name + " session closed before setup completed"):
		default:
		}
		s.events <- voice.Event{Type: voice.EventClosed}
		close(s.events)
	}()
	for {
		_, data, err := s.conn.Read(s.ctx)
		if err != nil {
			if s.ctx.Err() == nil {
				loopErr = err
				s.client.log.Error(s.client.provider.LogScope+"_READ", err)
				s.emit(voice.Event{Type: voice.EventError, Err: err})
			}
			return
		}
		var event serverEvent
		if err := json.Unmarshal(data, &event); err != nil {
			s.client.log.Error(s.client.provider.LogScope+"_READ", err)
			s.emit(voice.Event{Type: voice.EventError,
				Err: fmt.Errorf("%s event: %w", s.client.provider.Name, err)})
			continue
		}
		s.dispatch(event)
	}
}

func (s *connSession) dispatch(event serverEvent) {
	switch event.Type {
	case "session.updated":
		s.mu.Lock()
		s.started = true
		s.mu.Unlock()
		select {
		case s.ready <- nil:
		default:
		}
	case "input_audio_buffer.speech_started":
		// Caller barged in; server VAD interrupts the response.
		s.emit(voice.Event{Type: voice.EventInterrupted})
	case "input_audio_buffer.dtmf_event_received":
		s.emit(voice.Event{Type: voice.EventDTMF, Digit: event.Digit})
	case "conversation.item.input_audio_transcription.updated":
		// Cumulative transcript (may correct earlier words): replace,
		// do not append.
		if event.Transcript != "" {
			s.emit(voice.Event{Type: voice.EventUserTranscript, Text: event.Transcript})
		}
	case "conversation.item.input_audio_transcription.delta":
		if event.Delta != "" {
			s.emit(voice.Event{Type: voice.EventUserTranscript, Text: event.Delta})
		}
	case "conversation.item.input_audio_transcription.completed":
		if event.Transcript != "" {
			err := s.memory.Record(agent.RoleUser, event.Transcript)
			s.emit(voice.Event{Type: voice.EventUserTranscript, Text: event.Transcript, Final: true})
			if err != nil {
				s.emit(voice.Event{Type: voice.EventError, Err: err})
			}
		}
	case "response.output_audio.delta", "response.audio.delta":
		raw, err := base64.StdEncoding.DecodeString(event.Delta)
		if err != nil {
			s.emit(voice.Event{Type: voice.EventError, Err: fmt.Errorf("audio delta: %w", err)})
			return
		}
		audio, err := voice.Convert(raw, wireFormat, s.output)
		if err != nil {
			s.emit(voice.Event{Type: voice.EventError, Err: err})
			return
		}
		s.emit(voice.Event{Type: voice.EventAudio, Audio: audio})
	case "response.output_audio_transcript.delta", "response.audio_transcript.delta":
		if event.Delta != "" {
			s.mu.Lock()
			s.agentText.WriteString(event.Delta)
			s.mu.Unlock()
			s.emit(voice.Event{Type: voice.EventAgentTranscript, Text: event.Delta})
		}
	case "response.function_call_arguments.done":
		if !s.claimCall(event.CallID) {
			return
		}
		go s.runTool(agent.ToolCall{
			ID: event.CallID, Name: event.Name,
			Arguments: json.RawMessage(event.Arguments),
		})
	case "response.output_item.done":
		if event.Item != nil && event.Item.Type == "function_call" {
			// Providers emit this alongside function_call_arguments.done
			// for the same call; claimCall deduplicates so the tool
			// executes once whichever event arrives first.
			if event.Item.Name != "" && s.claimCall(event.Item.CallID) {
				go s.runTool(agent.ToolCall{
					ID: event.Item.CallID, Name: event.Item.Name,
					Arguments: json.RawMessage(event.Item.Arguments),
				})
			}
		}
	case "response.done":
		s.mu.Lock()
		text := s.agentText.String()
		s.agentText.Reset()
		s.mu.Unlock()
		if text != "" {
			err := s.memory.Record(agent.RoleAssistant, text)
			s.emit(voice.Event{Type: voice.EventAgentTranscript, Text: text, Final: true})
			if err != nil {
				s.emit(voice.Event{Type: voice.EventError, Err: err})
			}
		}
		var usage *agent.Usage
		if event.Response != nil && event.Response.Usage != nil {
			usage = &agent.Usage{
				InputTokens:  event.Response.Usage.InputTokens,
				OutputTokens: event.Response.Usage.OutputTokens,
			}
		}
		s.emit(voice.Event{Type: voice.EventTurnComplete, Usage: usage})
	case "error":
		message := "provider error"
		if event.Error != nil && event.Error.Message != "" {
			message = event.Error.Message
		}
		err := errors.New(s.client.provider.Name + ": " + message)
		s.client.log.Error(s.client.provider.LogScope+"_ERROR", err)
		// An error before setup completes fails Connect.
		s.mu.Lock()
		started := s.started
		s.mu.Unlock()
		if !started {
			select {
			case s.ready <- err:
			default:
			}
			return
		}
		s.emit(voice.Event{Type: voice.EventError, Err: err})
	}
}

// claimCall returns true the first time a call ID is seen, so a tool
// executes once even when the provider reports it twice.
func (s *connSession) claimCall(callID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seenCalls == nil {
		s.seenCalls = map[string]bool{}
	}
	if s.seenCalls[callID] {
		return false
	}
	s.seenCalls[callID] = true
	return true
}

func (s *connSession) runTool(call agent.ToolCall) {
	if len(call.Arguments) == 0 {
		call.Arguments = json.RawMessage(`{}`)
	}
	s.emit(voice.Event{Type: voice.EventToolCall, ToolCall: &call})
	output, _ := voice.ExecuteTool(s.ctx, s.cfg, call, s.client.log)
	err := s.write(s.ctx, map[string]interface{}{
		"type": "conversation.item.create",
		"item": map[string]interface{}{
			"type": "function_call_output", "call_id": call.ID, "output": output,
		},
	})
	if err == nil {
		err = s.write(s.ctx, map[string]interface{}{"type": "response.create"})
	}
	if err != nil && s.ctx.Err() == nil {
		s.client.log.Error(s.client.provider.LogScope+"_TOOL", err)
		s.emit(voice.Event{Type: voice.EventError, Err: err})
	}
}
