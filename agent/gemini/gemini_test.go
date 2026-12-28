package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kelchy/go-lib/agent"
	"google.golang.org/genai"
)

const responseJSON = `{
  "candidates": [{
    "content": {"role": "model", "parts": [
      {"text": "thinking", "thought": true},
      {"text": "Let me check. "},
      {"functionCall": {"id": "call_1", "name": "lookup", "args": {"id": "42"}}, "thoughtSignature": "c2ln"},
      {"functionCall": {"name": "ping"}}
    ]},
    "finishReason": "STOP"
  }],
  "usageMetadata": {"promptTokenCount": 11, "candidatesTokenCount": 7, "totalTokenCount": 18}
}`

func TestComplete(t *testing.T) {
	var gotBody map[string]interface{}
	var gotKey, gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-goog-api-key")
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responseJSON))
	}))
	defer server.Close()

	client, err := New("test-key", "test-model",
		WithBaseURL(server.URL),
		WithMaxTokens(123),
		WithTemperature(0.5),
		WithHTTPClient(server.Client()),
		WithLogger("erroronly"),
	)
	if err != nil {
		t.Fatal(err)
	}
	if client.Model() != "test-model" {
		t.Fatalf("Model() = %q", client.Model())
	}
	resp, err := client.Complete(nil, agent.Request{ //nolint:staticcheck // nil ctx is part of the API contract
		System: "be brief",
		Messages: []agent.Message{
			{Role: agent.RoleSystem, Content: "extra system"},
			{Role: agent.RoleUser, Content: "look up 42"},
			{Role: agent.RoleAssistant, Content: "checking", ToolCalls: []agent.ToolCall{
				{ID: "call_0", Name: "lookup", Arguments: json.RawMessage(`{"id":"41"}`), Signature: []byte("sig")},
				{ID: "call_x", Name: "ping"},
			}},
			{Role: agent.RoleTool, ToolCallID: "call_0", Content: "found"},
			{Role: agent.RoleTool, ToolCallID: "call_x", Content: "boom", IsError: true},
			{Role: agent.RoleTool, ToolCallID: "orphan", Content: "lost"},
			{Role: agent.RoleAssistant},
			{Role: agent.RoleUser, Content: "and 42?"},
		},
		Tools: []agent.ToolSpec{
			{
				Name:        "lookup",
				Description: "look things up",
				Schema:      json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`),
			},
			{Name: "ping"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotKey != "test-key" || !strings.HasSuffix(gotPath, "/models/test-model:generateContent") {
		t.Fatalf("auth/path = %q %q", gotKey, gotPath)
	}
	if resp.Message.Content != "Let me check. " || len(resp.Message.ToolCalls) != 2 ||
		resp.Message.ToolCalls[0].ID != "call_1" ||
		resp.Message.ToolCalls[0].Name != "lookup" ||
		string(resp.Message.ToolCalls[0].Arguments) != `{"id":"42"}` ||
		string(resp.Message.ToolCalls[0].Signature) != "sig" ||
		len(resp.Message.ToolCalls[1].Signature) != 0 ||
		resp.Message.ToolCalls[1].ID != "call_2" ||
		string(resp.Message.ToolCalls[1].Arguments) != `{}` ||
		resp.Usage.InputTokens != 11 || resp.Usage.OutputTokens != 7 ||
		resp.StopReason != "STOP" {
		t.Fatalf("resp = %+v", resp)
	}
	generation, _ := gotBody["generationConfig"].(map[string]interface{})
	if generation["maxOutputTokens"] != float64(123) || generation["temperature"] != 0.5 {
		t.Fatalf("generationConfig = %v", gotBody)
	}
	system, _ := gotBody["systemInstruction"].(map[string]interface{})
	systemParts, _ := system["parts"].([]interface{})
	systemPart, _ := systemParts[0].(map[string]interface{})
	if systemPart["text"] != "be brief\n\nextra system" {
		t.Fatalf("systemInstruction = %v", system)
	}
	contents, _ := gotBody["contents"].([]interface{})
	if len(contents) != 7 {
		t.Fatalf("contents = %v", gotBody["contents"])
	}
	model, _ := contents[1].(map[string]interface{})
	if model["role"] != "model" {
		t.Fatalf("assistant content = %v", model)
	}
	modelParts, _ := model["parts"].([]interface{})
	callPart, _ := modelParts[1].(map[string]interface{})
	if callPart["thoughtSignature"] != "c2ln" {
		t.Fatalf("thoughtSignature not echoed: %v", callPart)
	}
	toolResult, _ := contents[2].(map[string]interface{})
	toolParts, _ := toolResult["parts"].([]interface{})
	toolPart, _ := toolParts[0].(map[string]interface{})
	functionResponse, _ := toolPart["functionResponse"].(map[string]interface{})
	response, _ := functionResponse["response"].(map[string]interface{})
	if functionResponse["name"] != "lookup" || functionResponse["id"] != "call_0" ||
		response["output"] != "found" {
		t.Fatalf("functionResponse = %v", functionResponse)
	}
	errorResult, _ := contents[3].(map[string]interface{})
	errorParts, _ := errorResult["parts"].([]interface{})
	errorPart, _ := errorParts[0].(map[string]interface{})
	errorResponse, _ := errorPart["functionResponse"].(map[string]interface{})
	errorBody, _ := errorResponse["response"].(map[string]interface{})
	if errorResponse["name"] != "ping" || errorBody["error"] != "boom" {
		t.Fatalf("error functionResponse = %v", errorResponse)
	}
	orphan, _ := contents[4].(map[string]interface{})
	orphanParts, _ := orphan["parts"].([]interface{})
	orphanPart, _ := orphanParts[0].(map[string]interface{})
	orphanResponse, _ := orphanPart["functionResponse"].(map[string]interface{})
	if orphanResponse["name"] != "orphan" {
		t.Fatalf("orphan functionResponse = %v", orphanResponse)
	}
	tools, _ := gotBody["tools"].([]interface{})
	tool, _ := tools[0].(map[string]interface{})
	declarations, _ := tool["functionDeclarations"].([]interface{})
	if len(declarations) != 2 {
		t.Fatalf("declarations = %v", declarations)
	}
	declaration, _ := declarations[0].(map[string]interface{})
	parameters, _ := declaration["parametersJsonSchema"].(map[string]interface{})
	if declaration["name"] != "lookup" || parameters["additionalProperties"] != false {
		t.Fatalf("declaration = %v", declaration)
	}
	ping, _ := declarations[1].(map[string]interface{})
	pingParameters, _ := ping["parametersJsonSchema"].(map[string]interface{})
	if pingParameters["type"] != "object" {
		t.Fatalf("default parameters = %v", pingParameters)
	}
}

func TestCompleteNoCandidates(t *testing.T) {
	bodies := []string{
		`{"candidates":[],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":0}}`,
		`{"candidates":[{"finishReason":"SAFETY"}]}`,
	}
	for _, body := range bodies {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		client, err := New("test-key", "test-model", WithBaseURL(server.URL), WithLogger("erroronly"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Complete(context.Background(), agent.Request{
			Messages: []agent.Message{{Role: agent.RoleUser, Content: "hi"}},
		})
		server.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.Message.Content != "" || len(resp.Message.ToolCalls) != 0 {
			t.Fatalf("resp = %+v", resp)
		}
	}
}

func TestCompleteStream(t *testing.T) {
	events := []string{
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hel"}]}}]}`,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"lo"},` +
			`{"functionCall":{"id":"call_1","name":"ping","args":{}},"thoughtSignature":"c2ln"}]},"finishReason":"STOP"}],` +
			`"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}`,
	}
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(strings.Join(events, "\n\n") + "\n\n"))
	}))
	defer server.Close()

	client, err := New("test-key", "test-model", WithBaseURL(server.URL), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	var deltas []string
	resp, err := client.CompleteStream(nil, agent.Request{ //nolint:staticcheck // nil ctx is part of the API contract
		Messages: []agent.Message{{Role: agent.RoleUser, Content: "hi"}},
	}, func(delta string) error {
		deltas = append(deltas, delta)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(gotPath, ":streamGenerateContent") {
		t.Fatalf("path = %q", gotPath)
	}
	if strings.Join(deltas, "") != "Hello" || resp.Message.Content != "Hello" ||
		len(resp.Message.ToolCalls) != 1 || string(resp.Message.ToolCalls[0].Signature) != "sig" || resp.StopReason != "STOP" ||
		resp.Usage.InputTokens != 5 || resp.Usage.OutputTokens != 3 {
		t.Fatalf("deltas = %v resp = %+v", deltas, resp)
	}

	// Nil callback is fine.
	if _, err := client.CompleteStream(context.Background(), agent.Request{
		Messages: []agent.Message{{Role: agent.RoleUser, Content: "hi"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	// Callback error aborts.
	if _, err := client.CompleteStream(context.Background(), agent.Request{
		Messages: []agent.Message{{Role: agent.RoleUser, Content: "hi"}},
	}, func(string) error { return errors.New("stop") }); err == nil {
		t.Fatal("expected callback error")
	}
}

func TestNewErrors(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	if _, err := New("", "model"); err == nil {
		t.Fatal("expected api key error")
	}
	if client, err := New("key", ""); err != nil || client.Model() != DefaultModel {
		t.Fatalf("default model client = %v, %v", client, err)
	}
	if _, err := New("key", "model", WithMaxTokens(0)); err == nil {
		t.Fatal("expected max tokens error")
	}
	if _, err := New("key", "model", WithLogger("bogus")); err == nil {
		t.Fatal("expected logger error")
	}
	t.Setenv("GOOGLE_API_KEY", "google-env")
	client, err := New("", "model")
	if err != nil || client.Model() != "model" {
		t.Fatalf("google env key client = %v, %v", client, err)
	}
	original := newSDKClient
	newSDKClient = func(context.Context, *genai.ClientConfig) (*genai.Client, error) {
		return nil, errors.New("sdk boom")
	}
	if _, err := New("key", "model"); err == nil {
		t.Fatal("expected sdk error")
	}
	newSDKClient = original
	t.Setenv("GEMINI_API_KEY", "gemini-env")
	client, err = New("", "model")
	if err != nil || client.Model() != "model" {
		t.Fatalf("gemini env key client = %v, %v", client, err)
	}
}

func TestCompleteErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"bad","status":"INVALID_ARGUMENT"}}`))
	}))
	defer server.Close()
	client, err := New("key", "model", WithBaseURL(server.URL), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	user := agent.Request{Messages: []agent.Message{{Role: agent.RoleUser, Content: "hi"}}}
	if _, err := client.Complete(context.Background(), user); err == nil {
		t.Fatal("expected API error")
	}
	if _, err := client.CompleteStream(context.Background(), user, nil); err == nil {
		t.Fatal("expected stream API error")
	}

	bad := []agent.Request{
		{Messages: []agent.Message{{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{
			{ID: "1", Name: "x", Arguments: json.RawMessage(`{bad`)},
		}}}},
		{Messages: []agent.Message{{Role: "bogus", Content: "hi"}}},
		{System: "only system"},
		{Messages: []agent.Message{{Role: agent.RoleSystem, Content: "only system"}}},
		{Messages: []agent.Message{{Role: agent.RoleUser, Content: "hi"}},
			Tools: []agent.ToolSpec{{Name: "x", Schema: json.RawMessage(`{bad`)}}},
	}
	for i, req := range bad {
		if _, err := client.Complete(context.Background(), req); err == nil {
			t.Fatalf("case %d: expected error", i)
		}
		if _, err := client.CompleteStream(context.Background(), req, nil); err == nil {
			t.Fatalf("case %d: expected stream error", i)
		}
	}
}

// An unsigned tool call — another provider's, or one stored before
// signatures were carried — gets a placeholder thought signature on the
// first call of the turn so the history is accepted; later calls and
// signed calls are unchanged.
func TestToContent_PlaceholderSignatureForForeignToolCalls(t *testing.T) {
	content, err := toContent(agent.Message{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{
		{ID: "a", Name: "x"},
		{ID: "b", Name: "y"},
	}}, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(content.Parts[0].ThoughtSignature); got != "skip_thought_signature_validator" {
		t.Fatalf("first signature = %q", got)
	}
	if len(content.Parts[1].ThoughtSignature) != 0 {
		t.Fatalf("second signature = %q, want none", content.Parts[1].ThoughtSignature)
	}
	signed, err := toContent(agent.Message{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{
		{ID: "a", Name: "x", Signature: []byte("sig")},
	}}, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(signed.Parts[0].ThoughtSignature); got != "sig" {
		t.Fatalf("signed signature = %q", got)
	}
}
