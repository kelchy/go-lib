package voice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/agent/voice"
)

// fakeServer scripts one Gemini Live connection: reads setup, replies
// setupComplete, then plays the given server messages and records
// client messages.
type fakeServer struct {
	received chan map[string]interface{}
	setup    chan map[string]interface{}
}

func startServer(t *testing.T, script []string) (*fakeServer, string) {
	t.Helper()
	fake := &fakeServer{
		received: make(chan map[string]interface{}, 32),
		setup:    make(chan map[string]interface{}, 1),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx := r.Context()
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var setup map[string]interface{}
		_ = json.Unmarshal(data, &setup)
		fake.setup <- setup
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"setupComplete":{}}`))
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
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	if _, err := New("", "gemini-4-live"); err == nil {
		t.Fatal("empty key")
	}
	if client, err := New("key", ""); err != nil || client.Model() != DefaultModel {
		t.Fatalf("default model client = %v, %v", client, err)
	}
	if _, err := New("key", "m", WithLogger("bogus")); err == nil {
		t.Fatal("bad logger")
	}
	t.Setenv("GOOGLE_API_KEY", "google-key")
	client, err := New("", "gemini-4-live", WithHTTPClient(http.DefaultClient))
	if err != nil || client.Model() != "gemini-4-live" {
		t.Fatalf("client %v %v", client, err)
	}
	t.Setenv("GEMINI_API_KEY", "gemini-key")
	if client, err = New("", "m"); err != nil || client.apiKey != "gemini-key" {
		t.Fatalf("env precedence %v", err)
	}
}

func TestConnectAndSession(t *testing.T) {
	audio := base64.StdEncoding.EncodeToString(make([]byte, 960)) // 20ms @24k
	fake, url := startServer(t, []string{
		`{"sessionResumptionUpdate":{"newHandle":"handle-1","resumable":true}}`,
		`{"serverContent":{"inputTranscription":{"text":"hel"}}}`,
		`{"serverContent":{"inputTranscription":{"text":"lo"}}}`,
		`{"serverContent":{"outputTranscription":{"text":"Hi there."}}}`,
		`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"` + audio + `"}}]}}}`,
		`{"usageMetadata":{"promptTokenCount":10,"responseTokenCount":20}}`,
		`{"serverContent":{"turnComplete":true}}`,
		`{"serverContent":{"interrupted":true}}`,
		`{"sessionResumptionUpdate":{"newHandle":"","resumable":false}}`,
		`{"serverContent":{"modelTurn":{"parts":[{"text":"hi"},{"inlineData":{"data":""}},{"inlineData":{"data":"!!!"}},{"inlineData":{"data":"AQ=="}}]}}}`,
		`{"goAway":{"timeLeft":"60s"}}`,
		`not json`,
		`{"sessionResumptionUpdate":{"newHandle":"","resumable":false}}`,
		`{"serverContent":{"modelTurn":{"parts":[{"text":"hi"},{"inlineData":{"data":""}},{"inlineData":{"data":"!!!"}}]}}}`,
	})
	client, _ := New("key", "gemini-4-live", WithBaseURL(url))
	tool := agent.FuncTool{ToolName: "echo", ToolDescription: "echo",
		Fn: func(_ context.Context, args json.RawMessage) (string, error) {
			return string(args), nil
		}}
	session, err := client.Connect(context.Background(), voice.Config{
		Instructions: "Be brief.", Voice: "Puck", Language: "en-US",
		Tools: []agent.Tool{tool}, ResumeHandle: "old-handle", OutputFormat: voice.MuLawFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	setup := <-fake.setup
	setupBody, _ := json.Marshal(setup)
	for _, want := range []string{`"models/gemini-4-live"`, `"Puck"`, `"en-US"`,
		`"Be brief."`, `"echo"`, `"old-handle"`, `"sessionResumption"`,
		`"inputAudioTranscription"`, `"contextWindowCompression"`} {
		if !strings.Contains(string(setupBody), want) {
			t.Fatalf("setup missing %s: %s", want, setupBody)
		}
	}
	if session.InputFormat() != voice.PCM16Format(16000) ||
		session.OutputFormat() != voice.MuLawFormat() {
		t.Fatal("formats")
	}
	if err := session.SendAudio(context.Background(), make([]byte, 640)); err != nil {
		t.Fatal(err)
	}
	if err := session.SendText(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	if err := session.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Drain to the goAway error, checking key events on the way.
	var sawAudio, sawFinalUser, sawFinalAgent, sawInterrupted bool
	deadline := time.After(5 * time.Second)
loop:
	for {
		select {
		case event := <-session.Events():
			switch event.Type {
			case voice.EventAudio:
				sawAudio = len(event.Audio) == 160
			case voice.EventUserTranscript:
				if event.Final && event.Text == "hello" {
					sawFinalUser = true
				}
			case voice.EventAgentTranscript:
				if event.Final && event.Text == "Hi there." {
					sawFinalAgent = true
				}
			case voice.EventInterrupted:
				sawInterrupted = true
			case voice.EventTurnComplete:
				if event.Usage == nil || event.Usage.InputTokens != 10 {
					t.Fatalf("usage %+v", event.Usage)
				}
			case voice.EventError:
				if strings.Contains(event.Err.Error(), "reconnect") {
					break loop
				}
			}
		case <-deadline:
			t.Fatal("timed out draining events")
		}
	}
	if !sawAudio || !sawFinalUser || !sawFinalAgent || !sawInterrupted {
		t.Fatalf("audio %v user %v agent %v interrupted %v",
			sawAudio, sawFinalUser, sawFinalAgent, sawInterrupted)
	}
	if handle := session.(*Session).ResumeHandle(); handle != "handle-1" {
		t.Fatalf("handle %q", handle)
	}
	// Client messages arrived: audio, text.
	var kinds []string
	for len(kinds) < 2 {
		message := <-fake.received
		if input, ok := message["realtimeInput"].(map[string]interface{}); ok {
			if _, ok := input["audio"]; ok {
				kinds = append(kinds, "audio")
			}
			if _, ok := input["text"]; ok {
				kinds = append(kinds, "text")
			}
		}
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	nextEvent(t, session, voice.EventClosed)
}

func TestToolCall(t *testing.T) {
	fake, url := startServer(t, []string{
		`{"toolCall":{"functionCalls":[{"id":"fc1","name":"echo","args":{"a":1}}]}}`,
		`{"toolCallCancellation":{"ids":["fc2"]}}`,
		`{"toolCall":{"functionCalls":[{"id":"fc2","name":"echo","args":{}}]}}`,
		`{"toolCall":{"functionCalls":[{"id":"fc3","name":"missing"}]}}`,
	})
	client, _ := New("key", "models/gemini-4-live", WithBaseURL(url+"?x=1"))
	tool := agent.FuncTool{ToolName: "echo",
		Fn: func(_ context.Context, args json.RawMessage) (string, error) {
			return string(args), nil
		}}
	session, err := client.Connect(nil, voice.Config{ //nolint:staticcheck // nil ctx is part of the API contract
		Tools:       []agent.Tool{tool},
		InputFormat: voice.MuLawFormat(), OutputFormat: voice.MuLawFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	if session.InputFormat() != voice.MuLawFormat() {
		t.Fatal("custom format")
	}
	// mu-law in converts to PCM16 16k on the wire.
	if err := session.SendAudio(context.Background(), make([]byte, 160)); err != nil {
		t.Fatal(err)
	}
	_ = session.SendAudio(context.Background(), []byte{1})
	responses := map[string]map[string]interface{}{}
	deadline := time.After(5 * time.Second)
	for len(responses) < 2 {
		select {
		case message := <-fake.received:
			if response, ok := message["toolResponse"].(map[string]interface{}); ok {
				list := response["functionResponses"].([]interface{})
				first := list[0].(map[string]interface{})
				responses[first["id"].(string)] = first
			}
		case <-deadline:
			t.Fatalf("tool responses %v", responses)
		}
	}
	if responses["fc1"]["response"].(map[string]interface{})["result"] != `{"a":1}` {
		t.Fatalf("fc1 %+v", responses["fc1"])
	}
	if _, ok := responses["fc3"]["response"].(map[string]interface{})["error"]; !ok {
		t.Fatalf("fc3 %+v", responses["fc3"])
	}
	if _, ok := responses["fc2"]; ok {
		t.Fatal("cancelled tool answered")
	}
	// Wait for the cancelled call to be dropped, not just unanswered.
	deadline = time.After(5 * time.Second)
	for {
		inner := session.(*Session)
		inner.mu.Lock()
		pending := len(inner.cancelled)
		inner.mu.Unlock()
		if pending == 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("cancelled call never dropped")
		case <-time.After(time.Millisecond):
		}
	}
}

func TestConnectErrors(t *testing.T) {
	client, _ := New("key", "m", WithBaseURL("ws://127.0.0.1:1"))
	if _, err := client.Connect(context.Background(), voice.Config{}); err == nil {
		t.Fatal("dial error")
	}
	if _, err := client.Connect(context.Background(),
		voice.Config{Tools: []agent.Tool{nil}}); err == nil {
		t.Fatal("bad config")
	}
	// Server that never completes setup: ctx cancel unblocks Connect.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, _ = conn.Read(r.Context())
		<-r.Context().Done()
	}))
	defer server.Close()
	client2, _ := New("key", "m",
		WithBaseURL("ws"+strings.TrimPrefix(server.URL, "http")))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := client2.Connect(ctx, voice.Config{}); err == nil {
		t.Fatal("setup timeout")
	}
	// Server closes immediately: setup never completes.
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.CloseNow()
	}))
	defer server2.Close()
	client3, _ := New("key", "m",
		WithBaseURL("ws"+strings.TrimPrefix(server2.URL, "http")))
	if _, err := client3.Connect(context.Background(), voice.Config{}); err == nil {
		t.Fatal("closed before setup")
	}
}

func TestMoreErrors(t *testing.T) {
	// Invalid tool schema JSON fails setup marshal.
	_, url := startServer(t, nil)
	client, _ := New("key", "m", WithBaseURL(url))
	bad := agent.FuncTool{ToolName: "bad", ToolSchema: json.RawMessage(`{`),
		Fn: func(context.Context, json.RawMessage) (string, error) { return "", nil }}
	if _, err := client.Connect(context.Background(),
		voice.Config{Tools: []agent.Tool{bad}}); err == nil {
		t.Fatal("marshal error")
	}
	// Odd PCM16 audio fails conversion; server close surfaces EventError.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_, _, _ = conn.Read(r.Context())
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		_ = conn.CloseNow()
	}))
	defer server.Close()
	client2, _ := New("key", "m", WithBaseURL("ws"+strings.TrimPrefix(server.URL, "http")))
	session, err := client2.Connect(context.Background(), voice.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.SendAudio(context.Background(), []byte{1}); err == nil {
		t.Fatal("odd pcm")
	}
	nextEvent(t, session, voice.EventError)
	nextEvent(t, session, voice.EventClosed)
}

func TestRunToolWriteError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			_ = conn.CloseNow()
		}
	}))
	defer server.Close()
	conn, _, err := websocket.Dial(context.Background(),
		"ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	client, _ := New("key", "m")
	tool := agent.FuncTool{ToolName: "echo",
		Fn: func(context.Context, json.RawMessage) (string, error) { return "ok", nil }}
	s := &Session{
		client: client, conn: conn,
		cfg:    voice.Config{Tools: []agent.Tool{tool}},
		events: make(chan voice.Event, 4),
		ctx:    context.Background(), cancelled: map[string]bool{},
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
		t.Fatal("write error event")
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
		`{"serverContent":{"inputTranscription":{"text":"hello again"}}}`,
		`{"serverContent":{"outputTranscription":{"text":"Welcome back."}}}`,
		`{"serverContent":{"turnComplete":true}}`,
	})
	client, _ := New("key", "gemini-4-live", WithBaseURL(url))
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
	setup := <-fake.setup
	body, _ := json.Marshal(setup)
	for _, want := range []string{"Be brief.", "Previous conversation",
		"user: earlier question", "assistant: earlier answer"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("setup missing %q: %s", want, body)
		}
	}
	nextEvent(t, session, voice.EventTurnComplete)
	if len(memory.saved) != 4 ||
		memory.saved[2].Role != agent.RoleUser || memory.saved[2].Content != "hello again" ||
		memory.saved[3].Role != agent.RoleAssistant || memory.saved[3].Content != "Welcome back." {
		t.Fatalf("saved %v", memory.saved)
	}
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
		`{"serverContent":{"inputTranscription":{"text":"hello"}}}`,
		`{"serverContent":{"outputTranscription":{"text":"Hi."}}}`,
		`{"serverContent":{"turnComplete":true}}`,
	})
	client, _ := New("key", "gemini-4-live", WithBaseURL(url))
	memory := &fakeMemory{saveErr: errors.New("store down")}
	session, err := client.Connect(context.Background(), voice.Config{
		Memory: memory, SessionID: "s1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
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
