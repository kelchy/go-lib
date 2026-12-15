package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kelchy/go-lib/common"
)

type recordedSpan struct {
	name  string
	attrs map[string]interface{}
	err   error
	ended bool
}

func (s *recordedSpan) SetAttributes(attrs ...common.Attr) {
	for _, attr := range attrs {
		s.attrs[attr.Key] = attr.Value
	}
}

func (s *recordedSpan) RecordError(err error) { s.err = err }
func (s *recordedSpan) End()                  { s.ended = true }

type recordedHistogram struct {
	name  string
	value float64
	attrs map[string]interface{}
}

type recordingObserver struct {
	spans      []*recordedSpan
	histograms []recordedHistogram
}

type spanCtxKey struct{}

func (o *recordingObserver) Start(ctx context.Context, name string, attrs ...common.Attr) (context.Context, common.Span) {
	span := &recordedSpan{name: name, attrs: map[string]interface{}{}}
	span.SetAttributes(attrs...)
	o.spans = append(o.spans, span)
	return context.WithValue(ctx, spanCtxKey{}, name), span
}

func (o *recordingObserver) Histogram(_ context.Context, name string, value float64, attrs ...common.Attr) {
	h := recordedHistogram{name: name, value: value, attrs: map[string]interface{}{}}
	for _, attr := range attrs {
		h.attrs[attr.Key] = attr.Value
	}
	o.histograms = append(o.histograms, h)
}

func (o *recordingObserver) span(name string) *recordedSpan {
	for _, span := range o.spans {
		if span.name == name {
			return span
		}
	}
	return nil
}

type observerModel struct {
	step    int
	sawSpan interface{}
}

func (m *observerModel) Complete(ctx context.Context, _ Request) (Response, error) {
	m.step++
	m.sawSpan = ctx.Value(spanCtxKey{})
	if m.step == 1 {
		return Response{
			Message:    Message{ToolCalls: []ToolCall{{ID: "1", Name: "echo", Arguments: json.RawMessage(`{"text":"hi"}`)}}},
			Usage:      Usage{InputTokens: 10, OutputTokens: 5},
			StopReason: "tool_calls",
		}, nil
	}
	return Response{
		Message:    Message{Content: "done"},
		Usage:      Usage{InputTokens: 20, OutputTokens: 7},
		StopReason: "stop",
	}, nil
}

func TestObserverSpansAndMetrics(t *testing.T) {
	obs := &recordingObserver{}
	model := &observerModel{}
	harness, err := New(model,
		WithObserver(obs),
		WithAgentName("support"),
		WithModelProvider("anthropic"),
		WithModelName("test-model"),
		WithCaptureContent(true),
		WithMemory(NewInMemoryMemory()),
		WithTools(FuncTool{
			ToolName:   "echo",
			ToolSchema: json.RawMessage(`{"type":"object"}`),
			Fn: func(_ context.Context, _ json.RawMessage) (string, error) {
				return "echoed", nil
			},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	result, err := harness.RunSession(context.Background(), "session-1", "hello")
	if err != nil || result.Text != "done" {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if model.sawSpan != "chat test-model" {
		t.Fatalf("model ctx span = %v, want chat span parenting", model.sawSpan)
	}
	run := obs.span("invoke_agent support")
	if run == nil || !run.ended {
		t.Fatalf("run span = %+v", run)
	}
	if run.attrs["gen_ai.conversation.id"] != "session-1" ||
		run.attrs["gen_ai.agent.name"] != "support" ||
		run.attrs["gen_ai.usage.input_tokens"] != 30 ||
		run.attrs["gen_ai.input.messages"] != "hello" {
		t.Fatalf("run attrs = %v", run.attrs)
	}
	chat := obs.span("chat test-model")
	if chat == nil || chat.attrs[common.SpanKindAttr] != "client" ||
		chat.attrs["gen_ai.provider.name"] != "anthropic" ||
		chat.attrs["gen_ai.output.messages"] != nil {
		t.Fatalf("chat span = %+v", chat)
	}
	tool := obs.span("execute_tool echo")
	if tool == nil || tool.attrs["gen_ai.tool.call.id"] != "1" ||
		tool.attrs["gen_ai.tool.call.result"] != "echoed" ||
		tool.attrs["gen_ai.tool.call.arguments"] != `{"text":"hi"}` {
		t.Fatalf("tool span = %+v", tool)
	}
	if obs.span("agent.memory.load") == nil || obs.span("agent.memory.save") == nil {
		t.Fatal("memory spans missing")
	}
	var tokenRecords, durationRecords int
	for _, h := range obs.histograms {
		switch h.name {
		case "gen_ai.client.token.usage":
			tokenRecords++
		case "gen_ai.client.operation.duration":
			durationRecords++
		}
	}
	if tokenRecords != 4 || durationRecords != 2 {
		t.Fatalf("histograms = %+v", obs.histograms)
	}
	for _, span := range obs.spans {
		if !span.ended {
			t.Fatalf("span %q not ended", span.name)
		}
	}
}

type failingModel struct{}

func (failingModel) Complete(_ context.Context, _ Request) (Response, error) {
	return Response{}, errors.New("model down")
}

type observerMemory struct{ loadErr, saveErr error }

func (m observerMemory) Load(_ context.Context, _ string) ([]Message, error) {
	return nil, m.loadErr
}

func (m observerMemory) Save(_ context.Context, _ string, _ []Message) error {
	return m.saveErr
}

func TestObserverErrorPaths(t *testing.T) {
	// Model error, no names configured, capture off.
	obs := &recordingObserver{}
	harness, err := New(failingModel{}, WithObserver(obs))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Run(context.Background(), strings.Repeat("x", 5000)); err == nil {
		t.Fatal("expected model error")
	}
	if obs.span("invoke_agent") == nil || obs.span("invoke_agent").err == nil {
		t.Fatal("run span must record the error")
	}
	if obs.span("chat") == nil || obs.span("chat").err == nil {
		t.Fatal("chat span must record the error")
	}

	// Memory load error.
	obs = &recordingObserver{}
	harness, err = New(failingModel{}, WithObserver(obs),
		WithMemory(observerMemory{loadErr: errors.New("load down")}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.RunSession(context.Background(), "s", "hi"); err == nil {
		t.Fatal("expected load error")
	}
	if obs.span("agent.memory.load").err == nil {
		t.Fatal("load span must record the error")
	}

	// Memory save error.
	obs = &recordingObserver{}
	oneShot := &observerModel{step: 1}
	harness, err = New(oneShot, WithObserver(obs),
		WithMemory(observerMemory{saveErr: errors.New("save down")}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.RunSession(context.Background(), "s", "hi"); err == nil {
		t.Fatal("expected save error")
	}
	if obs.span("agent.memory.save").err == nil {
		t.Fatal("save span must record the error")
	}

	// Compactor success and error.
	obs = &recordingObserver{}
	oneShot = &observerModel{step: 1}
	harness, err = New(oneShot, WithObserver(obs),
		WithMemory(NewInMemoryMemory()),
		WithCompactor(0, func(_ context.Context, messages []Message) ([]Message, error) {
			return messages[len(messages)-1:], nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.RunSession(context.Background(), "s", "hi"); err != nil {
		t.Fatal(err)
	}
	if obs.span("agent.compact") == nil || obs.span("agent.compact").attrs["agent.messages.after"] != 1 {
		t.Fatalf("compact span = %+v", obs.span("agent.compact"))
	}

	obs = &recordingObserver{}
	harness, err = New(failingModel{}, WithObserver(obs),
		WithCompactor(0, func(_ context.Context, _ []Message) ([]Message, error) {
			return nil, errors.New("compact down")
		}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Run(context.Background(), "hi"); err == nil {
		t.Fatal("expected compact error")
	}
	if obs.span("agent.compact").err == nil {
		t.Fatal("compact span must record the error")
	}
}

func TestObserverToolPaths(t *testing.T) {
	obs := &recordingObserver{}
	harness, err := New(failingModel{}, WithObserver(obs), WithCaptureContent(true),
		WithApproval(func(_ context.Context, call ToolCall) (bool, error) {
			if call.Name == "denied" {
				return false, nil
			}
			return true, errors.New("approval down")
		}),
		WithTools(
			FuncTool{ToolName: "denied", Fn: func(_ context.Context, _ json.RawMessage) (string, error) {
				return "", nil
			}},
			FuncTool{ToolName: "broken", Fn: func(_ context.Context, _ json.RawMessage) (string, error) {
				return "", errors.New("tool down")
			}},
		))
	if err != nil {
		t.Fatal(err)
	}
	msg := harness.callTool(context.Background(), ToolCall{ID: "1", Name: "missing"})
	if !msg.IsError || obs.span("execute_tool missing").err == nil {
		t.Fatalf("unknown tool msg = %+v", msg)
	}
	msg = harness.callTool(context.Background(), ToolCall{ID: "2", Name: "denied"})
	if !msg.IsError || obs.span("execute_tool denied").attrs["agent.tool.denied"] != true {
		t.Fatalf("denied msg = %+v", msg)
	}
	msg = harness.callTool(context.Background(), ToolCall{ID: "3", Name: "broken"})
	if !msg.IsError || obs.span("execute_tool broken").err == nil {
		t.Fatalf("approval error msg = %+v", msg)
	}

	// Tool execution error with approval passing.
	obs = &recordingObserver{}
	harness, err = New(failingModel{}, WithObserver(obs),
		WithTools(FuncTool{ToolName: "broken", Fn: func(_ context.Context, _ json.RawMessage) (string, error) {
			return "", errors.New("tool down")
		}}))
	if err != nil {
		t.Fatal(err)
	}
	msg = harness.callTool(context.Background(), ToolCall{ID: "4", Name: "broken", Arguments: json.RawMessage(`{}`)})
	if !msg.IsError || obs.span("execute_tool broken").err == nil {
		t.Fatalf("tool error msg = %+v", msg)
	}
}

func TestTruncateAndNoObserver(t *testing.T) {
	if truncate("short") != "short" {
		t.Fatal("short value must pass through")
	}
	long := truncate(strings.Repeat("x", 5000))
	if len(long) != 4096+len("...[truncated]") {
		t.Fatalf("truncated length = %d", len(long))
	}
	// Nil observer defaults to no-op and the harness still runs.
	harness, err := New(&observerModel{step: 1}, WithObserver(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Run(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
}

func TestRedactObserverSession(t *testing.T) {
	obs := &recordingObserver{}
	saveErr := errors.New("private save failure")
	model := &observerModel{}
	h, err := New(model, WithObserver(RedactObserver(obs)), WithMemory(observerMemory{saveErr: saveErr}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.RunSession(context.Background(), "private session", "private input"); err != saveErr {
		t.Fatalf("returned error = %v", err)
	}
	if len(obs.spans) != 6 || len(obs.histograms) != 6 || model.sawSpan != "chat" {
		t.Fatalf("spans = %d, metrics = %d, parent = %v", len(obs.spans), len(obs.histograms), model.sawSpan)
	}
	for _, span := range obs.spans {
		if !span.ended {
			t.Errorf("unfinished span %q", span.name)
		}
		for _, key := range []string{"gen_ai.conversation.id", "gen_ai.tool.name", "gen_ai.tool.call.id", "gen_ai.input.messages"} {
			if _, ok := span.attrs[key]; ok {
				t.Errorf("%s exposed %s", span.name, key)
			}
		}
		switch span.name {
		case "invoke_agent", "agent.memory.save", "execute_tool":
			if span.err != errRedacted {
				t.Errorf("%s error = %v", span.name, span.err)
			}
		case "chat", "agent.memory.load":
			if span.err != nil {
				t.Errorf("unexpected error on %s", span.name)
			}
		default:
			t.Errorf("unexpected span name %q", span.name)
		}
	}
	if obs.span("execute_tool").attrs["gen_ai.operation.name"] != "execute_tool" || obs.span("agent.memory.save").attrs["agent.memory.messages"] == nil {
		t.Fatal("missing operation or memory count")
	}
}

func TestRedactObserverAttributes(t *testing.T) {
	obs := &recordingObserver{}
	_, span := RedactObserver(obs).Start(context.Background(), "execute_tool private\nname")
	span.SetAttributes(common.StringAttr("gen_ai.tool.name", "private"), common.BoolAttr("agent.tool.denied", true))
	span.RecordError(nil)
	span.End()
	got := obs.span("execute_tool")
	if got == nil || got.err != nil || len(got.attrs) != 1 || got.attrs["agent.tool.denied"] != true {
		t.Fatalf("span = %+v", got)
	}
	_, noop := RedactObserver(nil).Start(context.Background(), "chat")
	noop.End()
}
