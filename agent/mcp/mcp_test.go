package agentmcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/mcp/client"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type fakeSession struct {
	tools     []*client.Tool
	listErr   error
	result    *client.CallToolResult
	callErr   error
	calledAs  string
	calledArg interface{}
}

func (s *fakeSession) ListTools(_ context.Context) ([]*client.Tool, error) {
	return s.tools, s.listErr
}

func (s *fakeSession) CallTool(_ context.Context, name string, arguments interface{}) (*client.CallToolResult, error) {
	s.calledAs = name
	s.calledArg = arguments
	return s.result, s.callErr
}

func echoSession() *fakeSession {
	return &fakeSession{
		tools: []*client.Tool{{
			Name:        "echo",
			Description: "echo text back",
			InputSchema: map[string]interface{}{"type": "object"},
		}},
		result: &client.CallToolResult{
			Content: []sdk.Content{&client.TextContent{Text: "hello"}},
		},
	}
}

func TestTools(t *testing.T) {
	session := echoSession()
	tools, err := Tools(nil, session, WithPrefix("mcp_"), WithLogger("erroronly")) //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 {
		t.Fatalf("got %d tools", len(tools))
	}
	if tools[0].Name() != "mcp_echo" || tools[0].Description() != "echo text back" {
		t.Fatalf("unexpected tool %q %q", tools[0].Name(), tools[0].Description())
	}
	if string(tools[0].Schema()) != `{"type":"object"}` {
		t.Fatalf("unexpected schema %s", tools[0].Schema())
	}
	out, err := tools[0].Call(nil, json.RawMessage(`{"text":"hello"}`)) //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil || out != "hello" {
		t.Fatalf("call = %q, %v", out, err)
	}
	if session.calledAs != "echo" {
		t.Fatalf("server called as %q, want original name", session.calledAs)
	}
	if arg, ok := session.calledArg.(map[string]interface{}); !ok || arg["text"] != "hello" {
		t.Fatalf("unexpected arguments %#v", session.calledArg)
	}
}

func TestToolsDefaultSchemaAndEmptyArguments(t *testing.T) {
	session := &fakeSession{
		tools:  []*client.Tool{{Name: "ping"}},
		result: &client.CallToolResult{},
	}
	tools, err := Tools(context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	if string(tools[0].Schema()) != `{"type":"object"}` {
		t.Fatalf("unexpected schema %s", tools[0].Schema())
	}
	out, err := tools[0].Call(context.Background(), nil)
	if err != nil || out != "" {
		t.Fatalf("call = %q, %v", out, err)
	}
	if arg, ok := session.calledArg.(map[string]interface{}); !ok || len(arg) != 0 {
		t.Fatalf("unexpected arguments %#v", session.calledArg)
	}
}

func TestToolsErrors(t *testing.T) {
	cases := []struct {
		name    string
		session Session
		opts    []Option
		want    string
	}{
		{"bad logger", echoSession(), []Option{WithLogger("bogus")}, "Invalid log type"},
		{"nil session", nil, nil, "session must not be nil"},
		{"list error", &fakeSession{listErr: errors.New("boom")}, nil, "boom"},
		{"nil tool", &fakeSession{tools: []*client.Tool{nil}}, nil, "must have a name"},
		{"blank name", &fakeSession{tools: []*client.Tool{{Name: " "}}}, nil, "must have a name"},
		{"duplicate", &fakeSession{tools: []*client.Tool{{Name: "echo"}, {Name: "echo"}}}, nil, "listed twice"},
		{"bad schema", &fakeSession{tools: []*client.Tool{{Name: "echo", InputSchema: func() {}}}}, nil, "schema"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Tools(context.Background(), tc.session, tc.opts...); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestCallErrors(t *testing.T) {
	tools, err := Tools(context.Background(), echoSession())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tools[0].Call(context.Background(), json.RawMessage(`{`)); err == nil || !strings.Contains(err.Error(), "arguments") {
		t.Fatalf("invalid JSON err = %v", err)
	}

	failing := echoSession()
	failing.callErr = errors.New("transport down")
	tools, err = Tools(context.Background(), failing)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tools[0].Call(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "transport down") {
		t.Fatalf("call err = %v", err)
	}

	toolError := echoSession()
	toolError.result = &client.CallToolResult{
		IsError: true,
		Content: []sdk.Content{&client.TextContent{Text: "nope"}},
	}
	tools, err = Tools(context.Background(), toolError)
	if err != nil {
		t.Fatal(err)
	}
	out, err := tools[0].Call(context.Background(), nil)
	if out != "nope" || err == nil || !strings.Contains(err.Error(), "failed: nope") {
		t.Fatalf("tool error = %q, %v", out, err)
	}
}

func TestResultText(t *testing.T) {
	cases := []struct {
		name   string
		result *client.CallToolResult
		want   string
	}{
		{"text joined", &client.CallToolResult{Content: []sdk.Content{
			&client.TextContent{Text: "one"}, &client.TextContent{Text: "two"},
		}}, "one\ntwo"},
		{"non-text marked", &client.CallToolResult{Content: []sdk.Content{
			&sdk.ImageContent{MIMEType: "image/png"},
		}}, "[non-text MCP content omitted]"},
		{"structured", &client.CallToolResult{
			StructuredContent: map[string]interface{}{"ok": true},
		}, `{"ok":true}`},
		{"empty", &client.CallToolResult{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resultText(tc.result); got != tc.want {
				t.Fatalf("resultText = %q, want %q", got, tc.want)
			}
		})
	}
}

// scriptedModel calls the MCP tool, then the local tool, then answers.
type scriptedModel struct{ step int }

func (m *scriptedModel) Complete(_ context.Context, req agent.Request) (agent.Response, error) {
	m.step++
	switch m.step {
	case 1:
		return agent.Response{Message: agent.Message{ToolCalls: []agent.ToolCall{
			{ID: "1", Name: "mcp_echo", Arguments: json.RawMessage(`{"text":"hello"}`)},
		}}}, nil
	case 2:
		return agent.Response{Message: agent.Message{ToolCalls: []agent.ToolCall{
			{ID: "2", Name: "local", Arguments: json.RawMessage(`{}`)},
		}}}, nil
	default:
		last := req.Messages[len(req.Messages)-1]
		return agent.Response{Message: agent.Message{Content: "done: " + last.Content}}, nil
	}
}

func TestNew(t *testing.T) {
	local := agent.FuncTool{
		ToolName:        "local",
		ToolDescription: "local tool",
		ToolSchema:      json.RawMessage(`{"type":"object"}`),
		Fn: func(_ context.Context, _ json.RawMessage) (string, error) {
			return "local result", nil
		},
	}
	harness, err := New(nil, &scriptedModel{}, echoSession(), //nolint:staticcheck // nil ctx is part of the API contract
		WithPrefix("mcp_"),
		WithTools(local),
		WithAgentOptions(agent.WithSystemPrompt("be helpful"), agent.WithMaxSteps(5)),
	)
	if err != nil {
		t.Fatal(err)
	}
	result, err := harness.Run(context.Background(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if result.Text != "done: local result" || len(result.ToolCalls) != 2 {
		t.Fatalf("unexpected result %+v", result)
	}
}

func TestNewErrors(t *testing.T) {
	if _, err := New(context.Background(), &scriptedModel{}, echoSession(), WithLogger("bogus")); err == nil {
		t.Fatal("expected logger error")
	}
	if _, err := New(context.Background(), &scriptedModel{}, nil); err == nil || !strings.Contains(err.Error(), "session must not be nil") {
		t.Fatalf("nil session err = %v", err)
	}
	if _, err := New(context.Background(), nil, echoSession()); err == nil || !strings.Contains(err.Error(), "model must not be nil") {
		t.Fatalf("nil model err = %v", err)
	}
}
