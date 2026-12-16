package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scriptedModel returns queued responses and records requests.
type scriptedModel struct {
	responses []Response
	err       error
	requests  []Request
}

func (m *scriptedModel) Complete(_ context.Context, req Request) (Response, error) {
	m.requests = append(m.requests, req)
	if m.err != nil {
		return Response{}, m.err
	}
	resp := m.responses[0]
	m.responses = m.responses[1:]
	return resp, nil
}

func toolResponse(calls ...ToolCall) Response {
	return Response{
		Message: Message{ToolCalls: calls},
		Usage:   Usage{InputTokens: 10, OutputTokens: 5},
	}
}

func textResponse(text string) Response {
	return Response{
		Message:    Message{Content: text},
		Usage:      Usage{InputTokens: 10, OutputTokens: 5},
		StopReason: "end_turn",
	}
}

func echoTool() Tool {
	return FuncTool{
		ToolName:        "echo",
		ToolDescription: "echo input",
		ToolSchema:      json.RawMessage(`{"type":"object"}`),
		Fn: func(_ context.Context, arguments json.RawMessage) (string, error) {
			return string(arguments), nil
		},
	}
}

func TestRunWithTool(t *testing.T) {
	model := &scriptedModel{responses: []Response{
		toolResponse(ToolCall{ID: "1", Name: "echo", Arguments: json.RawMessage(`{"x":1}`)}),
		textResponse("done"),
	}}
	var events []string
	harness, err := New(model,
		WithSystemPrompt("be helpful"),
		WithTools(echoTool()),
		WithHooks(Hooks{
			OnModelStart: func(_ context.Context, step int, _ Request) { events = append(events, "model-start") },
			OnModelEnd:   func(_ context.Context, step int, _ Response, _ error) { events = append(events, "model-end") },
			OnToolStart:  func(_ context.Context, _ ToolCall) { events = append(events, "tool-start") },
			OnToolEnd:    func(_ context.Context, _ ToolCall, _ string, _ error) { events = append(events, "tool-end") },
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	result, err := harness.Run(nil, "hi") //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil {
		t.Fatal(err)
	}
	if result.Text != "done" || result.Steps != 2 || len(result.ToolCalls) != 1 {
		t.Fatalf("result = %+v", result)
	}
	if result.Usage.InputTokens != 20 || result.Usage.OutputTokens != 10 {
		t.Fatalf("usage = %+v", result.Usage)
	}
	if model.requests[0].System != "be helpful" || len(model.requests[0].Tools) != 1 {
		t.Fatalf("request = %+v", model.requests[0])
	}
	toolMessage := model.requests[1].Messages[len(model.requests[1].Messages)-1]
	if toolMessage.Role != RoleTool || toolMessage.ToolCallID != "1" || toolMessage.Content != `{"x":1}` {
		t.Fatalf("tool message = %+v", toolMessage)
	}
	if strings.Join(events, ",") != "model-start,model-end,tool-start,tool-end,model-start,model-end" {
		t.Fatalf("events = %v", events)
	}
}

func TestRunToolFailuresFeedBack(t *testing.T) {
	failing := FuncTool{ToolName: "fail", Fn: func(context.Context, json.RawMessage) (string, error) {
		return "", errors.New("boom")
	}}
	model := &scriptedModel{responses: []Response{
		toolResponse(
			ToolCall{ID: "1", Name: "missing"},
			ToolCall{ID: "2", Name: "fail"},
			ToolCall{ID: "3", Name: "echo"},
		),
		textResponse("recovered"),
	}}
	harness, err := New(model, WithTools(failing, echoTool()),
		WithApproval(func(_ context.Context, call ToolCall) (bool, error) {
			if call.Name == "echo" {
				return false, nil
			}
			return true, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	result, err := harness.Run(context.Background(), "hi")
	if err != nil || result.Text != "recovered" {
		t.Fatalf("run = (%+v, %v)", result, err)
	}
	messages := model.requests[1].Messages
	for _, message := range messages[len(messages)-3:] {
		if !message.IsError {
			t.Fatalf("expected error tool message, got %+v", message)
		}
	}

	// Approval error also feeds back.
	model = &scriptedModel{responses: []Response{
		toolResponse(ToolCall{ID: "1", Name: "echo"}),
		textResponse("ok"),
	}}
	harness, err = New(model, WithTools(echoTool()),
		WithApproval(func(context.Context, ToolCall) (bool, error) {
			return false, errors.New("policy down")
		}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Run(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	last := model.requests[1].Messages
	if !strings.Contains(last[len(last)-1].Content, "approval failed") {
		t.Fatalf("approval error message = %+v", last[len(last)-1])
	}
}

func TestRunMaxStepsAndModelError(t *testing.T) {
	model := &scriptedModel{responses: []Response{
		toolResponse(ToolCall{ID: "1", Name: "echo"}),
		toolResponse(ToolCall{ID: "2", Name: "echo"}),
	}}
	harness, err := New(model, WithTools(echoTool()), WithMaxSteps(2))
	if err != nil {
		t.Fatal(err)
	}
	result, err := harness.Run(context.Background(), "hi")
	if !errors.Is(err, ErrMaxSteps) || result.Steps != 2 {
		t.Fatalf("max steps = (%+v, %v)", result, err)
	}

	harness, err = New(&scriptedModel{err: errors.New("provider down")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Run(context.Background(), "hi"); err == nil {
		t.Fatal("model error expected")
	}
}

func TestRunSessionMemory(t *testing.T) {
	memory := NewInMemoryMemory()
	model := &scriptedModel{responses: []Response{textResponse("first"), textResponse("second")}}
	harness, err := New(model, WithMemory(memory))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.RunSession(context.Background(), "s1", "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.RunSession(context.Background(), "s1", "two"); err != nil {
		t.Fatal(err)
	}
	if len(model.requests[1].Messages) != 3 {
		t.Fatalf("second run messages = %+v", model.requests[1].Messages)
	}

	// Load/save failures surface.
	harness, err = New(&scriptedModel{responses: []Response{textResponse("x")}},
		WithMemory(failingMemory{loadErr: errors.New("load down")}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.RunSession(context.Background(), "s1", "hi"); err == nil {
		t.Fatal("load error expected")
	}
	harness, err = New(&scriptedModel{responses: []Response{textResponse("x")}},
		WithMemory(failingMemory{saveErr: errors.New("save down")}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.RunSession(context.Background(), "s1", "hi"); err == nil {
		t.Fatal("save error expected")
	}
}

type failingMemory struct{ loadErr, saveErr error }

func (m failingMemory) Load(context.Context, string) ([]Message, error) {
	return nil, m.loadErr
}
func (m failingMemory) Save(context.Context, string, []Message) error { return m.saveErr }

func TestCompactor(t *testing.T) {
	model := &scriptedModel{responses: []Response{
		toolResponse(ToolCall{ID: "1", Name: "echo"}),
		textResponse("done"),
	}}
	harness, err := New(model, WithTools(echoTool()),
		WithCompactor(2, func(_ context.Context, messages []Message) ([]Message, error) {
			return messages[len(messages)-1:], nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Run(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if len(model.requests[1].Messages) != 1 {
		t.Fatalf("compacted messages = %+v", model.requests[1].Messages)
	}

	harness, err = New(&scriptedModel{responses: []Response{textResponse("x")}},
		WithCompactor(0, func(context.Context, []Message) ([]Message, error) {
			return nil, errors.New("compact down")
		}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Run(context.Background(), "hi"); err == nil {
		t.Fatal("compactor error expected")
	}
}

func TestToolTimeout(t *testing.T) {
	slow := FuncTool{ToolName: "slow", Fn: func(ctx context.Context, _ json.RawMessage) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}}
	model := &scriptedModel{responses: []Response{
		toolResponse(ToolCall{ID: "1", Name: "slow"}),
		textResponse("timed out gracefully"),
	}}
	harness, err := New(model, WithTools(slow), WithToolTimeout(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	result, err := harness.Run(context.Background(), "hi")
	if err != nil || result.Text != "timed out gracefully" {
		t.Fatalf("run = (%+v, %v)", result, err)
	}
}

func TestRunInto(t *testing.T) {
	harness, err := New(&scriptedModel{responses: []Response{textResponse(`{"answer":42}`)}})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Answer int `json:"answer"`
	}
	if err := harness.RunInto(context.Background(), "hi", &out); err != nil || out.Answer != 42 {
		t.Fatalf("RunInto = (%+v, %v)", out, err)
	}
	if err := harness.RunInto(context.Background(), "hi", nil); err == nil {
		t.Fatal("nil out expected error")
	}
	harness, err = New(&scriptedModel{responses: []Response{textResponse("not json")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := harness.RunInto(context.Background(), "hi", &out); err == nil {
		t.Fatal("invalid JSON expected error")
	}
	harness, err = New(&scriptedModel{err: errors.New("down")})
	if err != nil {
		t.Fatal(err)
	}
	if err := harness.RunInto(context.Background(), "hi", &out); err == nil {
		t.Fatal("model error expected")
	}
}

func TestAsToolSubagent(t *testing.T) {
	child, err := New(&scriptedModel{responses: []Response{textResponse("child answer")}})
	if err != nil {
		t.Fatal(err)
	}
	tool := AsTool("research", "research a topic", child)
	if tool.Name() != "research" || tool.Description() != "research a topic" || len(tool.Schema()) == 0 {
		t.Fatalf("tool = %v %v", tool.Name(), tool.Description())
	}
	output, err := tool.Call(context.Background(), json.RawMessage(`{"input":"topic"}`))
	if err != nil || output != "child answer" {
		t.Fatalf("call = (%q, %v)", output, err)
	}
	if _, err := tool.Call(context.Background(), json.RawMessage(`{`)); err == nil {
		t.Fatal("invalid arguments expected error")
	}
	failingChild, err := New(&scriptedModel{err: errors.New("down")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AsTool("x", "y", failingChild).Call(context.Background(), json.RawMessage(`{"input":"t"}`)); err == nil {
		t.Fatal("child error expected")
	}
}

func TestNewValidation(t *testing.T) {
	model := &scriptedModel{}
	if _, err := New(nil); err == nil {
		t.Fatal("nil model expected error")
	}
	if _, err := New(model, WithLogger("bogus")); err == nil {
		t.Fatal("invalid logger expected error")
	}
	if _, err := New(model, WithMaxSteps(0)); err == nil {
		t.Fatal("zero max steps expected error")
	}
	if _, err := New(model, WithToolTimeout(-time.Second)); err == nil {
		t.Fatal("negative tool timeout expected error")
	}
	if _, err := New(model, WithTools(nil)); err == nil {
		t.Fatal("nil tool expected error")
	}
	if _, err := New(model, WithTools(FuncTool{})); err == nil {
		t.Fatal("unnamed tool expected error")
	}
	if _, err := New(model, WithTools(echoTool(), echoTool())); err == nil {
		t.Fatal("duplicate tool expected error")
	}
	if _, err := New(model, WithInstructionsFile(filepath.Join(t.TempDir(), "missing.md"))); err == nil {
		t.Fatal("missing instructions file expected error")
	}
	path := filepath.Join(t.TempDir(), "AGENTS.md")
	if err := os.WriteFile(path, []byte("follow these rules"), 0o600); err != nil {
		t.Fatal(err)
	}
	harness, err := New(&scriptedModel{responses: []Response{textResponse("ok")}},
		WithInstructionsFile(path), WithLogger("erroronly"))
	if err != nil {
		t.Fatal(err)
	}
	if harness.system != "follow these rules" {
		t.Fatalf("system = %q", harness.system)
	}
}

func TestHarnessWithClone(t *testing.T) {
	model := &scriptedModel{responses: []Response{
		textResponse("clone"), textResponse("original"), textResponse("added"),
	}}
	original, err := New(model,
		WithSystemPrompt("original prompt"),
		WithTools(echoTool()),
		WithMemory(NewInMemoryMemory()),
	)
	if err != nil {
		t.Fatal(err)
	}
	memory := NewInMemoryMemory()
	clone, err := original.With(
		WithSystemPrompt("clone prompt"),
		WithToolSet(FuncTool{ToolName: "only", Fn: echoTool().Call}),
		WithMemory(memory),
		WithApproval(func(context.Context, ToolCall) (bool, error) { return false, nil }),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clone.RunSession(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	req := model.requests[0]
	if req.System != "clone prompt" || len(req.Tools) != 1 || req.Tools[0].Name != "only" {
		t.Fatalf("clone request %+v", req)
	}
	if saved, _ := memory.Load(context.Background(), "s"); len(saved) != 2 {
		t.Fatalf("clone memory %v", saved)
	}
	// Original is unchanged.
	if _, err := original.Run(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	req = model.requests[1]
	if req.System != "original prompt" || len(req.Tools) != 1 || req.Tools[0].Name != "echo" {
		t.Fatalf("original request %+v", req)
	}
	// WithTools adds to the carried set; WithToolSet in New replaces
	// tools registered before it.
	added, err := original.With(WithTools(FuncTool{ToolName: "extra", Fn: echoTool().Call}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := added.Run(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if tools := model.requests[2].Tools; len(tools) != 2 || tools[1].Name != "extra" {
		t.Fatalf("added tools %+v", tools)
	}
	replaced, err := New(model, WithTools(echoTool()),
		WithToolSet(FuncTool{ToolName: "only", Fn: echoTool().Call}))
	if err != nil || len(replaced.toolSpecs) != 1 || replaced.toolSpecs[0].Name != "only" {
		t.Fatalf("replaced %v %v", replaced, err)
	}
	// Invalid clones fail like New, and a logger option applies.
	if _, err := original.With(WithTools(echoTool())); err == nil {
		t.Fatal("duplicate tool clone accepted")
	}
	if _, err := original.With(WithMaxSteps(0)); err == nil {
		t.Fatal("bad max steps clone accepted")
	}
	if _, err := original.With(WithInstructionsFile(filepath.Join(t.TempDir(), "missing"))); err == nil {
		t.Fatal("missing instructions clone accepted")
	}
	if _, err := original.With(WithLogger("bogus")); err == nil {
		t.Fatal("bogus logger clone accepted")
	}
	if _, err := original.With(WithLogger("")); err != nil {
		t.Fatal(err)
	}
}
