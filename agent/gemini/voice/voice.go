// Package voice is the Gemini Live connector for the voice layer: it
// implements voice.Session over the Gemini Live WebSocket API, so a
// project plugs a Gemini speech-to-speech model into the same session
// interface as the other voice providers:
//
//	client, err := geminivoice.New("", "gemini-4-live")
//	session, err := client.Connect(ctx, voice.Config{
//	        Instructions: "You are a support agent.",
//	        Voice:        "Puck",
//	        Tools:        tools,
//	})
//
// Audio is PCM16 16 kHz in and 24 kHz out on the wire; Config formats
// convert at the edges. Sessions are resumable: keep the handle from
// Session.ResumeHandle and pass it as Config.ResumeHandle on the next
// Connect to continue across the provider's connection lifetime cap.
//
// This is a library, not a server: it owns no listener or call state.
//
// Logging follows the other modules: uppercase AGENT_VOICE_GEMINI_*
// scopes through github.com/kelchy/go-lib/log.
package voice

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

// DefaultModel is the model New uses when model is empty, so a
// project only names a model in code when it wants a different one.
const DefaultModel = "gemini-4-live"

const defaultEndpoint = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

// Client is a Gemini Live connector. It is safe for concurrent use;
// per-conversation state lives in the Session.
type Client struct {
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

// Option configures a Client at construction. Every voice connector
// exposes the same option shapes.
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

// New constructs the Gemini Live connector for model. An empty model
// uses DefaultModel; an empty apiKey falls back to GEMINI_API_KEY, then
// GOOGLE_API_KEY.
func New(apiKey, model string, opts ...Option) (*Client, error) {
	cfg := config{endpoint: defaultEndpoint}
	for _, opt := range opts {
		opt(&cfg)
	}
	l, err := log.New(cfg.logType)
	if err != nil {
		return nil, err
	}
	if apiKey == "" {
		apiKey = os.Getenv("GEMINI_API_KEY")
	}
	if apiKey == "" {
		apiKey = os.Getenv("GOOGLE_API_KEY")
	}
	if apiKey == "" {
		err = errors.New("gemini api key must not be empty")
		l.Error("AGENT_VOICE_GEMINI_NEW", err)
		return nil, err
	}
	if strings.TrimSpace(model) == "" {
		model = DefaultModel
	}
	return &Client{
		apiKey: apiKey, model: model, endpoint: cfg.endpoint,
		httpClient: cfg.httpClient, log: l,
	}, nil
}

// Model returns the configured model name.
func (c *Client) Model() string { return c.model }

// Connect opens one live session and waits for the provider to accept
// the setup before returning.
func (c *Client) Connect(ctx context.Context, cfg voice.Config) (voice.Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := cfg.Validate(); err != nil {
		c.log.Error("AGENT_VOICE_GEMINI_CONNECT", err)
		return nil, err
	}
	memory, instructions, err := voice.StartMemory(ctx, cfg, c.log)
	if err != nil {
		c.log.Error("AGENT_VOICE_GEMINI_CONNECT", err)
		return nil, err
	}
	cfg.Instructions = instructions
	url := c.endpoint
	if !strings.Contains(url, "key=") {
		separator := "?"
		if strings.Contains(url, "?") {
			separator = "&"
		}
		url += separator + "key=" + c.apiKey
	}
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: c.httpClient})
	if err != nil {
		c.log.Error("AGENT_VOICE_GEMINI_CONNECT", err)
		return nil, err
	}
	conn.SetReadLimit(16 << 20)

	input := cfg.InputFormat
	if input == (voice.Format{}) {
		input = voice.PCM16Format(16000)
	}
	output := cfg.OutputFormat
	if output == (voice.Format{}) {
		output = voice.PCM16Format(24000)
	}
	spanCtx, endSpan := voice.SessionSpan(ctx, cfg, "gemini", c.model)
	s := &Session{
		client: c, cfg: cfg, memory: memory, conn: conn, input: input, output: output,
		events: make(chan voice.Event, 64), endSpan: endSpan,
		ready: make(chan error, 1), cancelled: map[string]bool{},
	}
	s.ctx, s.cancel = context.WithCancel(spanCtx)
	if err := s.write(ctx, setupMessage(c.model, cfg)); err != nil {
		s.cancel()
		_ = conn.CloseNow()
		endSpan(err)
		c.log.Error("AGENT_VOICE_GEMINI_CONNECT", err)
		return nil, err
	}
	go s.readLoop()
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
	c.log.Out("AGENT_VOICE_GEMINI_CONNECT", "session started model="+c.model)
	return s, nil
}

func setupMessage(model string, cfg voice.Config) map[string]interface{} {
	speech := map[string]interface{}{}
	if cfg.Voice != "" {
		speech["voiceConfig"] = map[string]interface{}{
			"prebuiltVoiceConfig": map[string]interface{}{"voiceName": cfg.Voice},
		}
	}
	if cfg.Language != "" {
		speech["languageCode"] = cfg.Language
	}
	setup := map[string]interface{}{
		"model": "models/" + strings.TrimPrefix(model, "models/"),
		"generationConfig": map[string]interface{}{
			"responseModalities": []string{"AUDIO"},
			"speechConfig":       speech,
		},
		"inputAudioTranscription":  map[string]interface{}{},
		"outputAudioTranscription": map[string]interface{}{},
		"contextWindowCompression": map[string]interface{}{
			"slidingWindow": map[string]interface{}{},
		},
	}
	if cfg.Instructions != "" {
		setup["systemInstruction"] = map[string]interface{}{
			"parts": []map[string]interface{}{{"text": cfg.Instructions}},
		}
	}
	if specs, _ := voice.ToolSpecs(cfg.Tools); len(specs) > 0 {
		declarations := make([]map[string]interface{}, 0, len(specs))
		for _, spec := range specs {
			declarations = append(declarations, map[string]interface{}{
				"name":                 spec.Name,
				"description":          spec.Description,
				"parametersJsonSchema": json.RawMessage(spec.Schema),
			})
		}
		setup["tools"] = []map[string]interface{}{{"functionDeclarations": declarations}}
	}
	resumption := map[string]interface{}{}
	if cfg.ResumeHandle != "" {
		resumption["handle"] = cfg.ResumeHandle
	}
	setup["sessionResumption"] = resumption
	return map[string]interface{}{"setup": setup}
}

// Session is one live Gemini Live conversation.
type Session struct {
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

	writeMu sync.Mutex
	mu      sync.Mutex
	closed  bool
	handle  string
	// transcript accumulators for the current turn
	userText  strings.Builder
	agentText strings.Builder
	cancelled map[string]bool
	usage     *agent.Usage
}

func (s *Session) InputFormat() voice.Format  { return s.input }
func (s *Session) OutputFormat() voice.Format { return s.output }
func (s *Session) Events() <-chan voice.Event { return s.events }

// ResumeHandle is the latest resumable session handle, for
// Config.ResumeHandle on a later Connect. Empty until the provider
// issues one.
func (s *Session) ResumeHandle() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handle
}

func (s *Session) write(ctx context.Context, message interface{}) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.conn.Write(ctx, websocket.MessageText, data)
}

func (s *Session) SendAudio(ctx context.Context, audio []byte) error {
	converted, err := voice.Convert(audio, s.input, voice.PCM16Format(16000))
	if err != nil {
		return err
	}
	return s.write(ctx, map[string]interface{}{
		"realtimeInput": map[string]interface{}{
			"audio": map[string]interface{}{
				"data":     base64.StdEncoding.EncodeToString(converted),
				"mimeType": "audio/pcm;rate=16000",
			},
		},
	})
}

func (s *Session) SendText(ctx context.Context, text string) error {
	return s.write(ctx, map[string]interface{}{
		"realtimeInput": map[string]interface{}{"text": text},
	})
}

// Interrupt asks local playback to flush. The provider interrupts
// generation itself when caller speech is detected, so there is no
// wire message; the event drives Bridge's Flush.
func (s *Session) Interrupt(ctx context.Context) error {
	s.emit(voice.Event{Type: voice.EventInterrupted})
	return nil
}

func (s *Session) Close() error {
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

func (s *Session) emit(event voice.Event) {
	select {
	case s.events <- event:
	case <-s.ctx.Done():
	}
}

type serverMessage struct {
	SetupComplete *json.RawMessage `json:"setupComplete"`
	ServerContent *struct {
		ModelTurn *struct {
			Parts []struct {
				Text       string `json:"text"`
				InlineData *struct {
					MimeType string `json:"mimeType"`
					Data     string `json:"data"`
				} `json:"inlineData"`
			} `json:"parts"`
		} `json:"modelTurn"`
		InputTranscription *struct {
			Text string `json:"text"`
		} `json:"inputTranscription"`
		OutputTranscription *struct {
			Text string `json:"text"`
		} `json:"outputTranscription"`
		TurnComplete bool `json:"turnComplete"`
		Interrupted  bool `json:"interrupted"`
	} `json:"serverContent"`
	ToolCall *struct {
		FunctionCalls []struct {
			ID   string          `json:"id"`
			Name string          `json:"name"`
			Args json.RawMessage `json:"args"`
		} `json:"functionCalls"`
	} `json:"toolCall"`
	ToolCallCancellation *struct {
		IDs []string `json:"ids"`
	} `json:"toolCallCancellation"`
	SessionResumptionUpdate *struct {
		NewHandle string `json:"newHandle"`
		Resumable bool   `json:"resumable"`
	} `json:"sessionResumptionUpdate"`
	GoAway *struct {
		TimeLeft string `json:"timeLeft"`
	} `json:"goAway"`
	UsageMetadata *struct {
		PromptTokenCount   int `json:"promptTokenCount"`
		ResponseTokenCount int `json:"responseTokenCount"`
	} `json:"usageMetadata"`
}

func (s *Session) readLoop() {
	var loopErr error
	defer func() {
		s.endSpan(loopErr)
		// Unblock a Connect still waiting for setupComplete.
		select {
		case s.ready <- errors.New("gemini session closed before setup completed"):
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
				s.client.log.Error("AGENT_VOICE_GEMINI_READ", err)
				s.emit(voice.Event{Type: voice.EventError, Err: err})
			}
			return
		}
		var message serverMessage
		if err := json.Unmarshal(data, &message); err != nil {
			s.client.log.Error("AGENT_VOICE_GEMINI_READ", err)
			s.emit(voice.Event{Type: voice.EventError, Err: fmt.Errorf("gemini message: %w", err)})
			continue
		}
		s.dispatch(message)
	}
}

func (s *Session) dispatch(message serverMessage) {
	if message.SetupComplete != nil {
		select {
		case s.ready <- nil:
		default:
		}
	}
	if message.UsageMetadata != nil {
		s.mu.Lock()
		s.usage = &agent.Usage{
			InputTokens:  message.UsageMetadata.PromptTokenCount,
			OutputTokens: message.UsageMetadata.ResponseTokenCount,
		}
		s.mu.Unlock()
	}
	if message.SessionResumptionUpdate != nil &&
		message.SessionResumptionUpdate.Resumable &&
		message.SessionResumptionUpdate.NewHandle != "" {
		s.mu.Lock()
		s.handle = message.SessionResumptionUpdate.NewHandle
		s.mu.Unlock()
	}
	if message.GoAway != nil {
		err := fmt.Errorf("gemini connection ending in %s; reconnect with ResumeHandle", message.GoAway.TimeLeft)
		s.client.log.Error("AGENT_VOICE_GEMINI_GOAWAY", err)
		s.emit(voice.Event{Type: voice.EventError, Err: err})
	}
	if message.ToolCallCancellation != nil {
		s.mu.Lock()
		for _, id := range message.ToolCallCancellation.IDs {
			s.cancelled[id] = true
		}
		s.mu.Unlock()
	}
	if message.ToolCall != nil {
		for _, call := range message.ToolCall.FunctionCalls {
			go s.runTool(agent.ToolCall{ID: call.ID, Name: call.Name, Arguments: call.Args})
		}
	}
	if message.ServerContent == nil {
		return
	}
	content := message.ServerContent
	if content.Interrupted {
		s.emit(voice.Event{Type: voice.EventInterrupted})
	}
	if content.InputTranscription != nil && content.InputTranscription.Text != "" {
		s.mu.Lock()
		s.userText.WriteString(content.InputTranscription.Text)
		s.mu.Unlock()
		s.emit(voice.Event{Type: voice.EventUserTranscript, Text: content.InputTranscription.Text})
	}
	if content.OutputTranscription != nil && content.OutputTranscription.Text != "" {
		s.mu.Lock()
		s.agentText.WriteString(content.OutputTranscription.Text)
		s.mu.Unlock()
		s.emit(voice.Event{Type: voice.EventAgentTranscript, Text: content.OutputTranscription.Text})
	}
	if content.ModelTurn != nil {
		for _, part := range content.ModelTurn.Parts {
			if part.InlineData == nil || part.InlineData.Data == "" {
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(part.InlineData.Data)
			if err != nil {
				s.emit(voice.Event{Type: voice.EventError, Err: fmt.Errorf("gemini audio: %w", err)})
				continue
			}
			audio, err := voice.Convert(raw, voice.PCM16Format(24000), s.output)
			if err != nil {
				s.emit(voice.Event{Type: voice.EventError, Err: err})
				continue
			}
			s.emit(voice.Event{Type: voice.EventAudio, Audio: audio})
		}
	}
	if content.TurnComplete {
		s.mu.Lock()
		user, agentText, usage := s.userText.String(), s.agentText.String(), s.usage
		s.userText.Reset()
		s.agentText.Reset()
		s.usage = nil
		s.mu.Unlock()
		var saveErrs []error
		if user != "" {
			if err := s.memory.Record(agent.RoleUser, user); err != nil {
				saveErrs = append(saveErrs, err)
			}
			s.emit(voice.Event{Type: voice.EventUserTranscript, Text: user, Final: true})
		}
		if agentText != "" {
			if err := s.memory.Record(agent.RoleAssistant, agentText); err != nil {
				saveErrs = append(saveErrs, err)
			}
			s.emit(voice.Event{Type: voice.EventAgentTranscript, Text: agentText, Final: true})
		}
		for _, err := range saveErrs {
			s.emit(voice.Event{Type: voice.EventError, Err: err})
		}
		s.emit(voice.Event{Type: voice.EventTurnComplete, Usage: usage})
	}
}

func (s *Session) runTool(call agent.ToolCall) {
	if len(call.Arguments) == 0 {
		call.Arguments = json.RawMessage(`{}`)
	}
	s.emit(voice.Event{Type: voice.EventToolCall, ToolCall: &call})
	output, isError := voice.ExecuteTool(s.ctx, s.cfg, call, s.client.log)
	s.mu.Lock()
	cancelled := s.cancelled[call.ID]
	delete(s.cancelled, call.ID)
	s.mu.Unlock()
	if cancelled {
		return
	}
	response := map[string]interface{}{"result": output}
	if isError {
		response = map[string]interface{}{"error": output}
	}
	err := s.write(s.ctx, map[string]interface{}{
		"toolResponse": map[string]interface{}{
			"functionResponses": []map[string]interface{}{{
				"id": call.ID, "name": call.Name, "response": response,
			}},
		},
	})
	if err != nil && s.ctx.Err() == nil {
		s.client.log.Error("AGENT_VOICE_GEMINI_TOOL", err)
		s.emit(voice.Event{Type: voice.EventError, Err: err})
	}
}
