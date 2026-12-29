package realtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/agent/voice"
)

type fakeServer struct {
	received chan map[string]interface{}
	update   chan map[string]interface{}
	auth     chan string
}

func startServer(t *testing.T, script []string) (*fakeServer, string) {
	t.Helper()
	fake := &fakeServer{
		received: make(chan map[string]interface{}, 32),
		update:   make(chan map[string]interface{}, 1),
		auth:     make(chan string, 1),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.auth <- r.Header.Get("Authorization") + " " + r.URL.RawQuery
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx := r.Context()
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.created"}`))
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var update map[string]interface{}
		_ = json.Unmarshal(data, &update)
		fake.update <- update
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.updated"}`))
		for _, message := range script {
			_ = conn.Write(ctx, websocket.MessageText, []byte(message))
		}
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var message map[string]interface{}
			_ = json.Unmarshal(data, &message)
			fake.received <- message
		}
	}))
	t.Cleanup(server.Close)
	return fake, "ws" + strings.TrimPrefix(server.URL, "http")
}

func openAIProvider() Provider {
	return Provider{Name: "openai", DefaultModel: "gpt-realtime", Endpoint: "wss://example.invalid/v1/realtime",
		EnvKeys: []string{"TEST_OPENAI_KEY"}, Flavor: OpenAI, LogScope: "AGENT_VOICE_OPENAI"}
}

func grokProvider() Provider {
	return Provider{Name: "grok", DefaultModel: "grok-voice-latest", Endpoint: "wss://example.invalid/v1/realtime",
		EnvKeys: []string{"TEST_XAI_KEY"}, Flavor: Grok, LogScope: "AGENT_VOICE_GROK"}
}

func nextEvent(t *testing.T, session voice.Session, want voice.EventType) voice.Event {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-session.Events():
			if !ok {
				t.Fatalf("events closed waiting for %s", want)
			}
			if event.Type == want {
				return event
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", want)
		}
	}
}

func TestNew(t *testing.T) {
	t.Setenv("TEST_OPENAI_KEY", "")
	if _, err := New(openAIProvider(), "", "gpt-realtime"); err == nil {
		t.Fatal("empty key")
	}
	if client, err := New(openAIProvider(), "key", ""); err != nil || client.Model() != "gpt-realtime" {
		t.Fatalf("default model client = %v, %v", client, err)
	}
	if _, err := New(openAIProvider(), "key", "m", WithLogger("bogus")); err == nil {
		t.Fatal("bad logger")
	}
	t.Setenv("TEST_OPENAI_KEY", "env-key")
	client, err := New(openAIProvider(), "", "gpt-realtime", WithHTTPClient(http.DefaultClient))
	if err != nil || client.Model() != "gpt-realtime" || client.apiKey != "env-key" {
		t.Fatalf("client %v", err)
	}
	if languageCode("en-US") != "en" || languageCode("en") != "en" {
		t.Fatal("language code")
	}
}

func TestOpenAISession(t *testing.T) {
	audio := base64.StdEncoding.EncodeToString(make([]byte, 960))
	fake, url := startServer(t, []string{
		`{"type":"conversation.item.input_audio_transcription.delta","delta":"hel"}`,
		`{"type":"conversation.item.input_audio_transcription.completed","transcript":"hello"}`,
		`{"type":"response.output_audio_transcript.delta","delta":"Hi "}`,
		`{"type":"response.audio_transcript.delta","delta":"there."}`,
		`{"type":"response.output_audio.delta","delta":"` + audio + `"}`,
		`{"type":"response.audio.delta","delta":"!!!bad"}`,
		`{"type":"input_audio_buffer.dtmf_event_received","digit":"5"}`,
		`{"type":"response.done","response":{"usage":{"input_tokens":7,"output_tokens":9}}}`,
		`{"type":"input_audio_buffer.speech_started"}`,
		`{"type":"error","error":{"message":"boom"}}`,
		`not json`,
	})
	client, _ := New(openAIProvider(), "key", "gpt-realtime", WithBaseURL(url))
	tool := agent.FuncTool{ToolName: "echo", ToolDescription: "echo",
		Fn: func(_ context.Context, args json.RawMessage) (string, error) {
			return string(args), nil
		}}
	session, err := client.Connect(context.Background(), voice.Config{
		Instructions: "Be brief.", Voice: "marin", Language: "en-US",
		Tools: []agent.Tool{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	if auth := <-fake.auth; !strings.Contains(auth, "Bearer key") ||
		!strings.Contains(auth, "model=gpt-realtime") {
		t.Fatalf("auth %q", auth)
	}
	update := <-fake.update
	body, _ := json.Marshal(update)
	for _, want := range []string{`"session.update"`, `"marin"`, `"Be brief."`,
		`"echo"`, `"audio/pcm"`, `"server_vad"`, `"gpt-4o-mini-transcribe"`,
		`"language":"en"`, `"output_modalities"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("update missing %s: %s", want, body)
		}
	}
	if session.InputFormat() != voice.PCM16Format(24000) {
		t.Fatal("input format")
	}
	if err := session.SendAudio(context.Background(), make([]byte, 960)); err != nil {
		t.Fatal(err)
	}
	if err := session.SendText(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	if err := session.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	var sawAudio, sawDTMF, sawInterrupted, sawFinal bool
	deadline := time.After(5 * time.Second)
loop:
	for {
		select {
		case event := <-session.Events():
			switch event.Type {
			case voice.EventAudio:
				sawAudio = len(event.Audio) == 960
			case voice.EventDTMF:
				sawDTMF = event.Digit == "5"
			case voice.EventInterrupted:
				sawInterrupted = true
			case voice.EventAgentTranscript:
				if event.Final && event.Text == "Hi there." {
					sawFinal = true
				}
			case voice.EventTurnComplete:
				if event.Usage == nil || event.Usage.InputTokens != 7 {
					t.Fatalf("usage %+v", event.Usage)
				}
			case voice.EventError:
				if strings.Contains(event.Err.Error(), "boom") {
					break loop
				}
			}
		case <-deadline:
			t.Fatal("timed out draining")
		}
	}
	if !sawAudio || !sawDTMF || !sawInterrupted || !sawFinal {
		t.Fatalf("audio %v dtmf %v interrupted %v final %v",
			sawAudio, sawDTMF, sawInterrupted, sawFinal)
	}
	// Client messages: append, item.create, response.create, cancel.
	var types []string
	for len(types) < 4 {
		message := <-fake.received
		types = append(types, message["type"].(string))
	}
	want := "input_audio_buffer.append,conversation.item.create,response.create,response.cancel"
	if strings.Join(types, ",") != want {
		t.Fatalf("client events %v", types)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	nextEvent(t, session, voice.EventClosed)
}

func TestGrokToolCallDedup(t *testing.T) {
	fake, url := startServer(t, []string{
		`{"type":"response.function_call_arguments.done","name":"echo","call_id":"c1","arguments":"{\"a\":1}"}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","name":"echo","call_id":"c1","arguments":"{\"a\":1}"}}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","name":"echo","call_id":"c2"}}`,
		`{"type":"response.output_item.done","item":{"type":"message"}}`,
		`{"type":"response.function_call_arguments.done","name":"echo","call_id":"c1","arguments":"{}"}`,
		`{"type":"response.output_audio.delta","delta":"AQ=="}`,
		`{"type":"conversation.item.input_audio_transcription.updated","transcript":"hel"}`,
		`{"type":"error"}`,
		`{"type":"response.done"}`,
	})
	client, _ := New(grokProvider(), "key", "grok-voice-latest", WithBaseURL(url+"?x=1"))
	var calls atomic.Int32
	tool := agent.FuncTool{ToolName: "echo",
		Fn: func(_ context.Context, args json.RawMessage) (string, error) {
			calls.Add(1)
			return string(args), nil
		}}
	session, err := client.Connect(nil, voice.Config{ //nolint:staticcheck // nil ctx is part of the API contract
		Instructions: "Hi.", Voice: "eve", Language: "en-US",
		Tools:       []agent.Tool{tool},
		InputFormat: voice.MuLawFormat(), OutputFormat: voice.MuLawFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	update := <-fake.update
	body, _ := json.Marshal(update)
	for _, want := range []string{`"eve"`, `"language_hint":"en-US"`, `"server_vad"`, `"echo"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("grok update missing %s: %s", want, body)
		}
	}
	if session.OutputFormat() != voice.MuLawFormat() {
		t.Fatal("output format")
	}
	// mu-law in, odd PCM would fail but mu-law frames convert cleanly.
	if err := session.SendAudio(context.Background(), make([]byte, 160)); err != nil {
		t.Fatal(err)
	}
	outputs := 0
	deadline := time.After(5 * time.Second)
	for outputs < 2 {
		select {
		case message := <-fake.received:
			if message["type"] == "conversation.item.create" {
				item := message["item"].(map[string]interface{})
				if item["type"] == "function_call_output" {
					outputs++
				}
			}
		case <-deadline:
			t.Fatalf("tool outputs %d calls %d", outputs, calls.Load())
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("tool executed %d times, want 2 (deduped)", calls.Load())
	}
	nextEvent(t, session, voice.EventTurnComplete)
}

func TestConnectErrors(t *testing.T) {
	client, _ := New(openAIProvider(), "key", "m", WithBaseURL("ws://127.0.0.1:1"))
	if _, err := client.Connect(context.Background(), voice.Config{}); err == nil {
		t.Fatal("dial error")
	}
	if _, err := client.Connect(context.Background(),
		voice.Config{Tools: []agent.Tool{nil}}); err == nil {
		t.Fatal("bad config")
	}
	// Error event before session.updated fails Connect.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, _ = conn.Read(r.Context())
		_ = conn.Write(r.Context(), websocket.MessageText,
			[]byte(`{"type":"error","error":{"message":"bad session"}}`))
		<-r.Context().Done()
	}))
	defer server.Close()
	client2, _ := New(openAIProvider(), "key", "m",
		WithBaseURL("ws"+strings.TrimPrefix(server.URL, "http")))
	if _, err := client2.Connect(context.Background(), voice.Config{}); err == nil ||
		!strings.Contains(err.Error(), "bad session") {
		t.Fatalf("setup error %v", err)
	}
	// Invalid tool schema fails the session.update marshal.
	_, url := startServer(t, nil)
	client3, _ := New(openAIProvider(), "key", "m", WithBaseURL(url))
	bad := agent.FuncTool{ToolName: "bad", ToolSchema: json.RawMessage(`{`),
		Fn: func(context.Context, json.RawMessage) (string, error) { return "", nil }}
	if _, err := client3.Connect(context.Background(),
		voice.Config{Tools: []agent.Tool{bad}}); err == nil {
		t.Fatal("marshal error")
	}
	// Server closes before session.updated.
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			_ = conn.CloseNow()
		}
	}))
	defer server2.Close()
	client4, _ := New(grokProvider(), "key", "m",
		WithBaseURL("ws"+strings.TrimPrefix(server2.URL, "http")))
	if _, err := client4.Connect(context.Background(), voice.Config{}); err == nil {
		t.Fatal("closed before setup")
	}
	// Context timeout while waiting for session.updated.
	server3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, _ = conn.Read(r.Context())
		<-r.Context().Done()
	}))
	defer server3.Close()
	client5, _ := New(openAIProvider(), "key", "m",
		WithBaseURL("ws"+strings.TrimPrefix(server3.URL, "http")))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := client5.Connect(ctx, voice.Config{}); err == nil {
		t.Fatal("setup timeout")
	}
}

func TestSessionErrors(t *testing.T) {
	// Server closes after setup: EventError then EventClosed.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_, _, _ = conn.Read(r.Context())
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"session.updated"}`))
		_ = conn.CloseNow()
	}))
	defer server.Close()
	client, _ := New(openAIProvider(), "key", "m",
		WithBaseURL("ws"+strings.TrimPrefix(server.URL, "http")))
	session, err := client.Connect(context.Background(), voice.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.SendAudio(context.Background(), []byte{1}); err == nil {
		t.Fatal("odd pcm")
	}
	nextEvent(t, session, voice.EventError)
	nextEvent(t, session, voice.EventClosed)

	// runTool write failure surfaces as EventError.
	conn, _, err := websocket.Dial(context.Background(),
		"ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	tool := agent.FuncTool{ToolName: "echo",
		Fn: func(context.Context, json.RawMessage) (string, error) { return "ok", nil }}
	s := &connSession{
		client: client, conn: conn,
		cfg:    voice.Config{Tools: []agent.Tool{tool}},
		events: make(chan voice.Event, 4),
		ctx:    context.Background(),
	}
	_ = conn.CloseNow()
	s.runTool(agent.ToolCall{ID: "1", Name: "echo"})
	var sawError bool
	for len(s.events) > 0 {
		if event := <-s.events; event.Type == voice.EventError {
			sawError = true
		}
	}
	if !sawError {
		t.Fatal("tool write error")
	}
	// SendText write failure.
	if err := s.SendText(context.Background(), "hi"); err == nil {
		t.Fatal("send text on closed conn")
	}
}

type fakeMemory struct {
	history []agent.Message
	loadErr error
	saveErr error
	saved   []agent.Message
}

func (m *fakeMemory) Load(context.Context, string) ([]agent.Message, error) {
	return m.history, m.loadErr
}

func (m *fakeMemory) Save(_ context.Context, _ string, messages []agent.Message) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	m.saved = append([]agent.Message(nil), messages...)
	return nil
}

func TestSessionMemory(t *testing.T) {
	fake, url := startServer(t, []string{
		`{"type":"conversation.item.input_audio_transcription.completed","transcript":"hello again"}`,
		`{"type":"response.output_audio_transcript.delta","delta":"Welcome back."}`,
		`{"type":"response.done"}`,
	})
	client, _ := New(openAIProvider(), "key", "gpt-realtime", WithBaseURL(url))
	memory := &fakeMemory{history: []agent.Message{
		{Role: agent.RoleUser, Content: "earlier question"},
		{Role: agent.RoleAssistant, Content: "earlier answer"},
	}}
	session, err := client.Connect(context.Background(), voice.Config{
		Instructions: "Be brief.", Memory: memory, SessionID: "s1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	update := <-fake.update
	body, _ := json.Marshal(update)
	for _, want := range []string{"Be brief.", "Previous conversation",
		"user: earlier question", "assistant: earlier answer"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("update missing %q: %s", want, body)
		}
	}
	nextEvent(t, session, voice.EventTurnComplete)
	if len(memory.saved) != 4 ||
		memory.saved[2].Role != agent.RoleUser || memory.saved[2].Content != "hello again" ||
		memory.saved[3].Role != agent.RoleAssistant || memory.saved[3].Content != "Welcome back." {
		t.Fatalf("saved %v", memory.saved)
	}
	// Load failure fails Connect; memory without session ID too.
	broken := &fakeMemory{loadErr: errors.New("store down")}
	if _, err := client.Connect(context.Background(), voice.Config{
		Memory: broken, SessionID: "s1",
	}); err == nil {
		t.Fatal("load error accepted")
	}
	if _, err := client.Connect(context.Background(), voice.Config{
		Memory: memory,
	}); err == nil {
		t.Fatal("memory without session id accepted")
	}
}

func TestSessionMemorySaveError(t *testing.T) {
	_, url := startServer(t, []string{
		`{"type":"conversation.item.input_audio_transcription.completed","transcript":"hello"}`,
		`{"type":"response.output_audio_transcript.delta","delta":"Hi."}`,
		`{"type":"response.done"}`,
	})
	client, _ := New(grokProvider(), "key", "grok-voice-latest", WithBaseURL(url))
	memory := &fakeMemory{saveErr: errors.New("store down")}
	session, err := client.Connect(context.Background(), voice.Config{
		Memory: memory, SessionID: "s1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	// Both saves fail and surface as non-fatal error events; the
	// turn still completes.
	errorsSeen := 0
	deadline := time.After(5 * time.Second)
loop:
	for {
		select {
		case event := <-session.Events():
			switch event.Type {
			case voice.EventError:
				if strings.Contains(event.Err.Error(), "store down") {
					errorsSeen++
				}
			case voice.EventTurnComplete:
				break loop
			}
		case <-deadline:
			t.Fatal("timed out")
		}
	}
	if errorsSeen != 2 {
		t.Fatalf("save errors %d", errorsSeen)
	}
}
