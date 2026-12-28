package openai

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
)

const completionJSON = `{
  "id": "chatcmpl-1", "object": "chat.completion", "created": 1, "model": "test-model",
  "choices": [{
    "index": 0, "finish_reason": "tool_calls",
    "message": {"role": "assistant", "content": "Let me check. ", "tool_calls": [
      {"id": "call_1", "type": "function", "function": {"name": "lookup", "arguments": "{\"id\":\"42\"}"}},
      {"id": "call_2", "type": "function", "function": {"name": "ping", "arguments": ""}},
      {"id": "call_3", "type": "custom", "custom": {"name": "raw", "input": "ignored"}}
    ]}
  }],
  "usage": {"prompt_tokens": 11, "completion_tokens": 7, "total_tokens": 18}
}`

func TestComplete(t *testing.T) {
	var gotBody map[string]interface{}
	var gotKey, gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(completionJSON))
	}))
	defer server.Close()

	client, err := New("sk-test", "test-model",
		WithBaseURL(server.URL),
		WithMaxTokens(123),
		WithTemperature(0.5),
		WithReasoningEffort(" none "),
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
				{ID: "call_0", Name: "lookup", Arguments: json.RawMessage(`{"id":"41"}`)},
				{ID: "call_x", Name: "ping"},
			}},
			{Role: agent.RoleTool, ToolCallID: "call_0", Content: "found"},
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
	if gotKey != "Bearer sk-test" || gotPath != "/chat/completions" {
		t.Fatalf("auth/path = %q %q", gotKey, gotPath)
	}
	if resp.Message.Content != "Let me check. " || len(resp.Message.ToolCalls) != 2 ||
		resp.Message.ToolCalls[0].Name != "lookup" ||
		string(resp.Message.ToolCalls[0].Arguments) != `{"id":"42"}` ||
		string(resp.Message.ToolCalls[1].Arguments) != `{}` ||
		resp.Usage.InputTokens != 11 || resp.Usage.OutputTokens != 7 ||
		resp.StopReason != "tool_calls" {
		t.Fatalf("resp = %+v", resp)
	}
	if gotBody["model"] != "test-model" || gotBody["max_completion_tokens"] != float64(123) ||
		gotBody["temperature"] != 0.5 || gotBody["reasoning_effort"] != "none" {
		t.Fatalf("body = %v", gotBody)
	}
	messages, _ := gotBody["messages"].([]interface{})
	if len(messages) != 7 {
		t.Fatalf("messages = %v", gotBody["messages"])
	}
	first, _ := messages[0].(map[string]interface{})
	second, _ := messages[1].(map[string]interface{})
	if first["role"] != "system" || second["role"] != "system" {
		t.Fatalf("system messages = %v %v", first, second)
	}
	assistant, _ := messages[3].(map[string]interface{})
	toolCalls, _ := assistant["tool_calls"].([]interface{})
	if len(toolCalls) != 2 {
		t.Fatalf("assistant tool_calls = %v", assistant)
	}
	toolResult, _ := messages[4].(map[string]interface{})
	if toolResult["role"] != "tool" || toolResult["tool_call_id"] != "call_0" {
		t.Fatalf("tool result = %v", toolResult)
	}
	tools, _ := gotBody["tools"].([]interface{})
	if len(tools) != 2 {
		t.Fatalf("tools = %v", gotBody["tools"])
	}
	tool, _ := tools[0].(map[string]interface{})
	function, _ := tool["function"].(map[string]interface{})
	parameters, _ := function["parameters"].(map[string]interface{})
	if parameters["additionalProperties"] != false {
		t.Fatalf("parameters = %v", parameters)
	}
	ping, _ := tools[1].(map[string]interface{})
	pingFunction, _ := ping["function"].(map[string]interface{})
	pingParameters, _ := pingFunction["parameters"].(map[string]interface{})
	if pingParameters["type"] != "object" {
		t.Fatalf("default parameters = %v", pingParameters)
	}
}

func TestCompleteNoChoices(t *testing.T) {
	var gotBody map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-2","object":"chat.completion","created":1,` +
			`"model":"test-model","choices":[],` +
			`"usage":{"prompt_tokens":3,"completion_tokens":0,"total_tokens":3}}`))
	}))
	defer server.Close()
	// An empty reasoning effort leaves the field unset.
	client, err := New("sk-test", "test-model", WithBaseURL(server.URL),
		WithReasoningEffort(""), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Complete(context.Background(), agent.Request{
		Messages: []agent.Message{{Role: agent.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := gotBody["reasoning_effort"]; ok {
		t.Fatalf("reasoning_effort sent by default: %v", gotBody)
	}
	if resp.Message.Content != "" || resp.StopReason != "" || resp.Usage.InputTokens != 3 {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestCompleteStream(t *testing.T) {
	chunk := func(delta, finish string) string {
		return `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,` +
			`"model":"test-model","choices":[{"index":0,"delta":` + delta +
			`,"finish_reason":` + finish + `}]}`
	}
	events := []string{
		chunk(`{"role":"assistant","content":""}`, "null"),
		chunk(`{"content":"Hel"}`, "null"),
		chunk(`{"content":"lo"}`, "null"),
		chunk(`{}`, `"stop"`),
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,` +
			`"model":"test-model","choices":[],` +
			`"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`,
		`data: [DONE]`,
	}
	var gotBody map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(strings.Join(events, "\n\n") + "\n\n"))
	}))
	defer server.Close()

	client, err := New("sk-test", "test-model", WithBaseURL(server.URL), WithLogger("erroronly"))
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
	if strings.Join(deltas, "") != "Hello" || resp.Message.Content != "Hello" ||
		resp.StopReason != "stop" || resp.Usage.InputTokens != 5 || resp.Usage.OutputTokens != 3 {
		t.Fatalf("deltas = %v resp = %+v", deltas, resp)
	}
	streamOptions, _ := gotBody["stream_options"].(map[string]interface{})
	if gotBody["stream"] != true || streamOptions["include_usage"] != true {
		t.Fatalf("stream body = %v", gotBody)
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
	t.Setenv("OPENAI_API_KEY", "")
	if _, err := New("", "model"); err == nil {
		t.Fatal("expected api key error")
	}
	if client, err := New("sk", ""); err != nil || client.Model() != DefaultModel {
		t.Fatalf("default model client = %v, %v", client, err)
	}
	if DefaultModel != "gpt-5.4-mini" {
		t.Fatalf("DefaultModel = %q", DefaultModel)
	}
	if _, err := New("sk", "model", WithMaxTokens(0)); err == nil {
		t.Fatal("expected max tokens error")
	}
	if _, err := New("sk", "model", WithLogger("bogus")); err == nil {
		t.Fatal("expected logger error")
	}
	t.Setenv("OPENAI_API_KEY", "sk-env")
	client, err := New("", "model")
	if err != nil || client.Model() != "model" {
		t.Fatalf("env key client = %v, %v", client, err)
	}
}

func TestCompleteErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"bad","type":"invalid_request_error","code":"bad_request"}}`))
	}))
	defer server.Close()
	client, err := New("sk", "model", WithBaseURL(server.URL), WithLogger("erroronly"))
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
