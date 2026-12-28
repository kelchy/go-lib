package anthropic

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

const messageJSON = `{
  "id": "msg_1", "type": "message", "role": "assistant", "model": "test-model",
  "content": [
    {"type": "text", "text": "Let me check. "},
    {"type": "tool_use", "id": "toolu_1", "name": "lookup", "input": {"id": "42"}},
    {"type": "tool_use", "id": "toolu_2", "name": "ping"},
    {"type": "thinking", "thinking": "ignored", "signature": "sig"}
  ],
  "stop_reason": "tool_use", "stop_sequence": null,
  "usage": {"input_tokens": 11, "output_tokens": 7}
}`

func TestComplete(t *testing.T) {
	var gotBody map[string]interface{}
	var gotKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-api-key")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(messageJSON))
	}))
	defer server.Close()

	client, err := New("sk-test", "test-model",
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
				{ID: "toolu_0", Name: "lookup", Arguments: json.RawMessage(`{"id":"41"}`)},
				{ID: "toolu_x", Name: "ping"},
			}},
			{Role: agent.RoleTool, ToolCallID: "toolu_0", Content: "found", IsError: false},
			{Role: agent.RoleAssistant},
			{Role: agent.RoleUser, Content: "and 42?"},
		},
		Tools: []agent.ToolSpec{{
			Name:        "lookup",
			Description: "look things up",
			Schema:      json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id",7],"additionalProperties":false}`),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotKey != "sk-test" {
		t.Fatalf("x-api-key = %q", gotKey)
	}
	if resp.Message.Content != "Let me check. " || len(resp.Message.ToolCalls) != 2 ||
		resp.Message.ToolCalls[0].Name != "lookup" ||
		string(resp.Message.ToolCalls[0].Arguments) != `{"id": "42"}` || string(resp.Message.ToolCalls[1].Arguments) != `{}` ||
		resp.Usage.InputTokens != 11 || resp.Usage.OutputTokens != 7 ||
		resp.StopReason != "tool_use" {
		t.Fatalf("resp = %+v", resp)
	}
	if gotBody["model"] != "test-model" || gotBody["max_tokens"] != float64(123) ||
		gotBody["temperature"] != 0.5 {
		t.Fatalf("body = %v", gotBody)
	}
	system, _ := gotBody["system"].([]interface{})
	if len(system) != 2 {
		t.Fatalf("system = %v", gotBody["system"])
	}
	messages, _ := gotBody["messages"].([]interface{})
	if len(messages) != 5 {
		t.Fatalf("messages = %v", gotBody["messages"])
	}
	tools, _ := gotBody["tools"].([]interface{})
	if len(tools) != 1 {
		t.Fatalf("tools = %v", gotBody["tools"])
	}
	tool, _ := tools[0].(map[string]interface{})
	schema, _ := tool["input_schema"].(map[string]interface{})
	if schema["additionalProperties"] != false {
		t.Fatalf("schema = %v", schema)
	}
}

func TestCompleteStream(t *testing.T) {
	events := []string{
		`event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"test-model","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":1}}}`,
		`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}`,
		`event: content_block_stop
data: {"type":"content_block_stop","index":0}`,
		`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`,
		`event: message_stop
data: {"type":"message_stop"}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
		resp.StopReason != "end_turn" || resp.Usage.InputTokens != 5 || resp.Usage.OutputTokens != 3 {
		t.Fatalf("deltas = %v resp = %+v", deltas, resp)
	}

	// Nil callback is fine.
	if _, err := client.CompleteStream(context.Background(), agent.Request{
		Messages: []agent.Message{{Role: agent.RoleUser, Content: "hi"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	// Accumulate error on an out-of-order delta.
	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":5,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n"))
	}))
	defer badServer.Close()
	badClient, err := New("sk-test", "test-model", WithBaseURL(badServer.URL), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badClient.CompleteStream(context.Background(), agent.Request{
		Messages: []agent.Message{{Role: agent.RoleUser, Content: "hi"}},
	}, nil); err == nil {
		t.Fatal("expected accumulate error")
	}
	// Callback error aborts.
	if _, err := client.CompleteStream(context.Background(), agent.Request{
		Messages: []agent.Message{{Role: agent.RoleUser, Content: "hi"}},
	}, func(string) error { return errors.New("stop") }); err == nil {
		t.Fatal("expected callback error")
	}
}

func TestNewErrors(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	if _, err := New("", "model"); err == nil {
		t.Fatal("expected api key error")
	}
	if client, err := New("sk", ""); err != nil || client.Model() != DefaultModel {
		t.Fatalf("default model client = %v, %v", client, err)
	}
	if _, err := New("sk", "model", WithMaxTokens(0)); err == nil {
		t.Fatal("expected max tokens error")
	}
	if _, err := New("sk", "model", WithLogger("bogus")); err == nil {
		t.Fatal("expected logger error")
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-env")
	client, err := New("", "model")
	if err != nil || client.Model() != "model" {
		t.Fatalf("env key client = %v, %v", client, err)
	}
}

func TestCompleteErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`))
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

// A history from another provider that repeats tool call IDs, or uses
// characters Anthropic rejects, gets unique valid IDs, each tool result
// following its call; the caller's messages are unchanged.
func TestUniqueToolIDs(t *testing.T) {
	in := []agent.Message{
		{Role: agent.RoleUser, Content: "hi"},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "call_1", Name: "a"}, {ID: "call_2", Name: "b"}}},
		{Role: agent.RoleTool, ToolCallID: "call_1", Content: "a1"},
		{Role: agent.RoleTool, ToolCallID: "call_2", Content: "b1"},
		{Role: agent.RoleAssistant, Content: "done"},
		{Role: agent.RoleAssistant, ToolCalls: []agent.ToolCall{{ID: "call_1", Name: "a"}, {ID: "x.y", Name: "c"}, {ID: "", Name: "d"}}},
		{Role: agent.RoleTool, ToolCallID: "call_1", Content: "a2"},
		{Role: agent.RoleTool, ToolCallID: "x.y", Content: "c2"},
		{Role: agent.RoleTool, ToolCallID: "", Content: "d2"},
		{Role: agent.RoleTool, ToolCallID: "unknown", Content: "e"},
	}
	out := uniqueToolIDs(in)
	got := []string{out[1].ToolCalls[0].ID, out[1].ToolCalls[1].ID, out[2].ToolCallID, out[3].ToolCallID,
		out[5].ToolCalls[0].ID, out[5].ToolCalls[1].ID, out[5].ToolCalls[2].ID,
		out[6].ToolCallID, out[7].ToolCallID, out[8].ToolCallID, out[9].ToolCallID}
	want := []string{"call_1", "call_2", "call_1", "call_2", "call_1_2", "x_y", "call",
		"call_1_2", "x_y", "call", "unknown"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ids %v, want %v", got, want)
		}
	}
	if in[5].ToolCalls[0].ID != "call_1" || in[6].ToolCallID != "call_1" {
		t.Fatal("caller's messages were modified")
	}
}
