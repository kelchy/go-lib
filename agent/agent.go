// Package agent provides a standard agentic harness: the run loop that
// drives a model, dispatches its tool calls, feeds results back, and
// repeats until the model answers or a limit is hit.
//
// The core depends only on interfaces. Model providers and memory stores
// are adapters in sibling modules, and MCP tool sources are adapted by the
// agent/mcp subpackage, so projects differ in prompt, tools and policy —
// never in loop mechanics, logging or safety plumbing. Importing this
// package alone does not pull in the MCP client or SDK.
//
// Logging follows the other modules: uppercase AGENT_* scopes through
// github.com/kelchy/go-lib/log. Observability is opt-in through
// WithObserver: plug in the otel singleton (or any common.Observer) and
// the harness emits invoke_agent, chat and execute_tool spans plus token
// and duration metrics; without one it emits nothing.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kelchy/go-lib/common"
	"github.com/kelchy/go-lib/log"
)

// Role of a message in a conversation.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ToolCall is a model-requested tool invocation. Signature is opaque
// provider data attached to the call (for example a reasoning
// signature some providers require echoed back with the call in later
// turns); the harness and tools never interpret it, but it must
// round-trip through memory unchanged.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Signature []byte          `json:"signature,omitempty"`
}

// Message is one conversation turn. Tool results use RoleTool with
// ToolCallID set to the call they answer; IsError marks a failed tool.
// ProviderData is opaque, provider-neutral data attached to the turn.
// Like ToolCall.Signature, the harness never interprets it and memory
// must round-trip it unchanged. Other providers may ignore it.
type Message struct {
	Role         Role       `json:"role"`
	Content      string     `json:"content,omitempty"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID   string     `json:"tool_call_id,omitempty"`
	IsError      bool       `json:"is_error,omitempty"`
	ProviderData []byte     `json:"provider_data,omitempty"`
}

// ToolSpec describes a tool to the model. Schema is a JSON Schema object.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
}

// Request is one model invocation.
type Request struct {
	System   string
	Messages []Message
	Tools    []ToolSpec
}

// Usage counts tokens for one or more model invocations.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// Response is one model reply.
type Response struct {
	Message    Message
	Usage      Usage
	StopReason string
}

// Model is implemented by provider adapters.
type Model interface {
	Complete(ctx context.Context, req Request) (Response, error)
}

// Tool is a callable capability. Call returns result text (JSON or plain);
// an error is fed back to the model as a failed tool result, not fatal.
type Tool interface {
	Name() string
	Description() string
	Schema() json.RawMessage
	Call(ctx context.Context, arguments json.RawMessage) (string, error)
}

// FuncTool adapts a function to Tool.
type FuncTool struct {
	ToolName        string
	ToolDescription string
	ToolSchema      json.RawMessage
	Fn              func(ctx context.Context, arguments json.RawMessage) (string, error)
}

func (t FuncTool) Name() string            { return t.ToolName }
func (t FuncTool) Description() string     { return t.ToolDescription }
func (t FuncTool) Schema() json.RawMessage { return t.ToolSchema }
func (t FuncTool) Call(ctx context.Context, arguments json.RawMessage) (string, error) {
	return t.Fn(ctx, arguments)
}

// Memory stores conversation history per session.
type Memory interface {
	Load(ctx context.Context, sessionID string) ([]Message, error)
	Save(ctx context.Context, sessionID string, messages []Message) error
}

// InMemoryMemory is a process-local Memory, for tests and CLI use.
type InMemoryMemory struct {
	mu       sync.Mutex
	sessions map[string][]Message
}

// NewInMemoryMemory creates an empty in-memory store.
func NewInMemoryMemory() *InMemoryMemory {
	return &InMemoryMemory{sessions: map[string][]Message{}}
}

func (m *InMemoryMemory) Load(_ context.Context, sessionID string) ([]Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Message(nil), m.sessions[sessionID]...), nil
}

func (m *InMemoryMemory) Save(_ context.Context, sessionID string, messages []Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[sessionID] = append([]Message(nil), messages...)
	return nil
}

// ApprovalFunc decides whether a tool call may run. Returning false feeds
// a denial back to the model; an error aborts the run.
type ApprovalFunc func(ctx context.Context, call ToolCall) (bool, error)

// Compactor shrinks history before a model call, for example by
// summarising older turns when the context window fills.
type Compactor func(ctx context.Context, messages []Message) ([]Message, error)

// Hooks observe a run. All fields are optional.
type Hooks struct {
	OnModelStart func(ctx context.Context, step int, req Request)
	OnModelEnd   func(ctx context.Context, step int, resp Response, err error)
	OnToolStart  func(ctx context.Context, call ToolCall)
	OnToolEnd    func(ctx context.Context, call ToolCall, result string, err error)
}

// ErrMaxSteps is returned when a run hits the step limit without a final
// answer. The partial Result is still returned.
var ErrMaxSteps = errors.New("agent: max steps exceeded")

// Result is the outcome of a run.
type Result struct {
	Text      string
	Messages  []Message
	Steps     int
	Usage     Usage
	ToolCalls []ToolCall
}

// Harness is an initialized agent.
type Harness struct {
	model        Model
	system       string
	tools        map[string]Tool
	toolSpecs    []ToolSpec
	maxSteps     int
	toolTimeout  time.Duration
	approval     ApprovalFunc
	hooks        Hooks
	memory       Memory
	compactor    Compactor
	compactAfter int
	observer     common.Observer
	agentName    string
	provider     string
	modelName    string
	capture      bool
	log          log.Log
}

type config struct {
	system       string
	tools        []Tool
	maxSteps     int
	toolTimeout  time.Duration
	approval     ApprovalFunc
	hooks        Hooks
	memory       Memory
	compactor    Compactor
	compactAfter int
	observer     common.Observer
	agentName    string
	provider     string
	modelName    string
	capture      bool
	logType      string
	err          error
}

// Option configures a Harness at construction.
type Option func(*config)

// WithSystemPrompt sets the system prompt.
func WithSystemPrompt(prompt string) Option {
	return func(c *config) { c.system = prompt }
}

// WithInstructionsFile loads the system prompt from a file (for example a
// project's AGENTS.md) at construction.
func WithInstructionsFile(path string) Option {
	return func(c *config) {
		content, err := os.ReadFile(path)
		if err != nil {
			c.err = err
			return
		}
		c.system = string(content)
	}
}

// WithTools registers tools the model may call. On a Harness.With
// clone it adds to the tools the harness already carries.
func WithTools(tools ...Tool) Option {
	return func(c *config) { c.tools = append(c.tools, tools...) }
}

// WithToolSet replaces the tool set: the model may call exactly
// these tools. Unlike WithTools it discards tools registered by
// earlier options (or carried by the harness being cloned).
func WithToolSet(tools ...Tool) Option {
	return func(c *config) { c.tools = append([]Tool(nil), tools...) }
}

// WithMaxSteps caps model invocations per run (default 25).
func WithMaxSteps(maxSteps int) Option {
	return func(c *config) { c.maxSteps = maxSteps }
}

// WithToolTimeout caps each tool call (default no timeout).
func WithToolTimeout(timeout time.Duration) Option {
	return func(c *config) { c.toolTimeout = timeout }
}

// WithApproval sets the tool approval policy.
func WithApproval(approval ApprovalFunc) Option {
	return func(c *config) { c.approval = approval }
}

// WithHooks sets run observers.
func WithHooks(hooks Hooks) Option {
	return func(c *config) { c.hooks = hooks }
}

// WithMemory sets the session history store.
func WithMemory(memory Memory) Option {
	return func(c *config) { c.memory = memory }
}

// WithCompactor shrinks history with compactor once it exceeds after
// messages, before each model call.
func WithCompactor(after int, compactor Compactor) Option {
	return func(c *config) {
		c.compactAfter = after
		c.compactor = compactor
	}
}

// WithObserver plugs in observability: the harness emits invoke_agent,
// chat and execute_tool spans and token/duration metrics through it. The
// otel module's singleton implements common.Observer. Nil (the default)
// emits nothing.
func WithObserver(observer common.Observer) Option {
	return func(c *config) { c.observer = observer }
}

// WithAgentName names the agent on invoke_agent spans
// (gen_ai.agent.name).
func WithAgentName(name string) Option {
	return func(c *config) { c.agentName = name }
}

// WithModelProvider names the model provider on chat spans
// (gen_ai.provider.name), for example "anthropic" or "openai".
func WithModelProvider(provider string) Option {
	return func(c *config) { c.provider = provider }
}

// WithModelName names the model on chat spans (gen_ai.request.model).
func WithModelName(name string) Option {
	return func(c *config) { c.modelName = name }
}

// WithCaptureContent records prompts, tool arguments and results on spans.
// Off by default: content can be sensitive and bulky. Captured values are
// truncated.
func WithCaptureContent(capture bool) Option {
	return func(c *config) { c.capture = capture }
}

// WithLogger changes the logger mode.
func WithLogger(logType string) Option {
	return func(c *config) { c.logType = logType }
}

// New - constructor function to initialize a harness
func New(model Model, opts ...Option) (*Harness, error) {
	cfg := config{maxSteps: 25}
	for _, opt := range opts {
		opt(&cfg)
	}
	l, err := log.New(cfg.logType)
	if err != nil {
		return nil, err
	}
	return build(model, cfg, l)
}

// With returns a copy of the harness with opts applied over its
// current configuration, leaving the original unchanged: a
// per-session variant (different prompt, tools, approval or memory)
// without rebuilding the model wiring. Options replace the setting
// they name, except WithTools, which adds to the carried tools;
// WithToolSet replaces them. The copy shares the model, logger and
// any setting no option names.
func (h *Harness) With(opts ...Option) (*Harness, error) {
	tools := make([]Tool, 0, len(h.toolSpecs))
	for _, spec := range h.toolSpecs {
		tools = append(tools, h.tools[spec.Name])
	}
	cfg := config{
		system: h.system, tools: tools, maxSteps: h.maxSteps,
		toolTimeout: h.toolTimeout, approval: h.approval, hooks: h.hooks,
		memory: h.memory, compactor: h.compactor, compactAfter: h.compactAfter,
		observer: h.observer, agentName: h.agentName, provider: h.provider,
		modelName: h.modelName, capture: h.capture,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	l := h.log
	if cfg.logType != "" {
		var err error
		if l, err = log.New(cfg.logType); err != nil {
			return nil, err
		}
	}
	return build(h.model, cfg, l)
}

func build(model Model, cfg config, l log.Log) (*Harness, error) {
	var err error
	if cfg.err != nil {
		l.Error("AGENT_NEW", cfg.err)
		return nil, cfg.err
	}
	if model == nil {
		err = errors.New("agent model must not be nil")
		l.Error("AGENT_NEW", err)
		return nil, err
	}
	if cfg.maxSteps <= 0 {
		err = errors.New("agent max steps must be positive")
		l.Error("AGENT_NEW", err)
		return nil, err
	}
	if cfg.toolTimeout < 0 {
		err = errors.New("agent tool timeout must not be negative")
		l.Error("AGENT_NEW", err)
		return nil, err
	}
	tools := map[string]Tool{}
	var specs []ToolSpec
	for _, tool := range cfg.tools {
		if tool == nil || strings.TrimSpace(tool.Name()) == "" {
			err = errors.New("agent tool must have a name")
			l.Error("AGENT_NEW", err)
			return nil, err
		}
		if _, exists := tools[tool.Name()]; exists {
			err = fmt.Errorf("agent tool %q registered twice", tool.Name())
			l.Error("AGENT_NEW", err)
			return nil, err
		}
		tools[tool.Name()] = tool
		specs = append(specs, ToolSpec{Name: tool.Name(), Description: tool.Description(), Schema: tool.Schema()})
	}
	observer := cfg.observer
	if observer == nil {
		observer = common.NoopObserver{}
	}
	return &Harness{
		model: model, system: cfg.system, tools: tools, toolSpecs: specs,
		maxSteps: cfg.maxSteps, toolTimeout: cfg.toolTimeout,
		approval: cfg.approval, hooks: cfg.hooks, memory: cfg.memory,
		compactor: cfg.compactor, compactAfter: cfg.compactAfter,
		observer: observer, agentName: cfg.agentName, provider: cfg.provider,
		modelName: cfg.modelName, capture: cfg.capture, log: l,
	}, nil
}

// Run runs one input to completion. ctx can be nil.
func (h *Harness) Run(ctx context.Context, input string) (Result, error) {
	return h.RunSession(ctx, "", input)
}

// RunSession runs one input in a session, loading and saving history
// through Memory when configured and sessionID is non-empty. ctx can be nil.
func (h *Harness) RunSession(ctx context.Context, sessionID, input string) (result Result, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, span := h.observer.Start(ctx, h.spanName("invoke_agent", h.agentName), h.runAttrs(sessionID, input)...)
	defer func() {
		span.SetAttributes(
			common.IntAttr("agent.steps", result.Steps),
			common.IntAttr("gen_ai.usage.input_tokens", result.Usage.InputTokens),
			common.IntAttr("gen_ai.usage.output_tokens", result.Usage.OutputTokens),
		)
		if err != nil {
			span.RecordError(err)
		}
		span.End()
	}()
	var messages []Message
	if h.memory != nil && sessionID != "" {
		loaded, loadErr := h.load(ctx, sessionID)
		if loadErr != nil {
			return Result{}, loadErr
		}
		messages = loaded
	}
	messages = append(messages, Message{Role: RoleUser, Content: input})

	for step := 1; step <= h.maxSteps; step++ {
		if h.compactor != nil && len(messages) > h.compactAfter {
			compacted, compactErr := h.compact(ctx, messages)
			if compactErr != nil {
				result.Messages = messages
				return result, compactErr
			}
			messages = compacted
		}
		req := Request{System: h.system, Messages: messages, Tools: h.toolSpecs}
		resp, modelErr := h.callModel(ctx, step, req)
		if modelErr != nil {
			result.Messages = messages
			return result, modelErr
		}
		result.Steps = step
		result.Usage.InputTokens += resp.Usage.InputTokens
		result.Usage.OutputTokens += resp.Usage.OutputTokens
		resp.Message.Role = RoleAssistant
		messages = append(messages, resp.Message)
		h.log.Out("AGENT_STEP", fmt.Sprintf("step %d tokens in=%d out=%d tool_calls=%d",
			step, resp.Usage.InputTokens, resp.Usage.OutputTokens, len(resp.Message.ToolCalls)))

		if len(resp.Message.ToolCalls) == 0 {
			result.Text = resp.Message.Content
			result.Messages = messages
			if saveErr := h.save(ctx, sessionID, messages); saveErr != nil {
				return result, saveErr
			}
			return result, nil
		}
		for _, call := range resp.Message.ToolCalls {
			result.ToolCalls = append(result.ToolCalls, call)
			messages = append(messages, h.callTool(ctx, call))
		}
	}
	result.Messages = messages
	h.log.Error("AGENT_RUN", ErrMaxSteps)
	return result, ErrMaxSteps
}

func (h *Harness) spanName(operation, name string) string {
	if name == "" {
		return operation
	}
	return operation + " " + name
}

func (h *Harness) runAttrs(sessionID, input string) []common.Attr {
	attrs := []common.Attr{common.StringAttr("gen_ai.operation.name", "invoke_agent")}
	if h.agentName != "" {
		attrs = append(attrs, common.StringAttr("gen_ai.agent.name", h.agentName))
	}
	if sessionID != "" {
		attrs = append(attrs, common.StringAttr("gen_ai.conversation.id", sessionID))
	}
	attrs = append(attrs, h.modelAttrs()...)
	if h.capture {
		attrs = append(attrs, common.StringAttr("gen_ai.input.messages", truncate(input)))
	}
	return attrs
}

func (h *Harness) modelAttrs() []common.Attr {
	var attrs []common.Attr
	if h.provider != "" {
		attrs = append(attrs, common.StringAttr("gen_ai.provider.name", h.provider))
	}
	if h.modelName != "" {
		attrs = append(attrs, common.StringAttr("gen_ai.request.model", h.modelName))
	}
	return attrs
}

func truncate(value string) string {
	const limit = 4096
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "...[truncated]"
}

func (h *Harness) load(ctx context.Context, sessionID string) ([]Message, error) {
	ctx, span := h.observer.Start(ctx, "agent.memory.load",
		common.StringAttr("gen_ai.conversation.id", sessionID))
	defer span.End()
	loaded, err := h.memory.Load(ctx, sessionID)
	if err != nil {
		span.RecordError(err)
		h.log.Error("AGENT_MEMORY_LOAD", err)
		return nil, err
	}
	span.SetAttributes(common.IntAttr("agent.memory.messages", len(loaded)))
	return loaded, nil
}

func (h *Harness) compact(ctx context.Context, messages []Message) ([]Message, error) {
	ctx, span := h.observer.Start(ctx, "agent.compact",
		common.IntAttr("agent.messages.before", len(messages)))
	defer span.End()
	compacted, err := h.compactor(ctx, messages)
	if err != nil {
		span.RecordError(err)
		h.log.Error("AGENT_COMPACT", err)
		return nil, err
	}
	span.SetAttributes(common.IntAttr("agent.messages.after", len(compacted)))
	return compacted, nil
}

func (h *Harness) callModel(ctx context.Context, step int, req Request) (Response, error) {
	attrs := []common.Attr{
		common.StringAttr(common.SpanKindAttr, "client"),
		common.StringAttr("gen_ai.operation.name", "chat"),
		common.IntAttr("agent.step", step),
	}
	attrs = append(attrs, h.modelAttrs()...)
	ctx, span := h.observer.Start(ctx, h.spanName("chat", h.modelName), attrs...)
	defer span.End()
	if h.hooks.OnModelStart != nil {
		h.hooks.OnModelStart(ctx, step, req)
	}
	started := time.Now()
	resp, err := h.model.Complete(ctx, req)
	duration := time.Since(started).Seconds()
	if h.hooks.OnModelEnd != nil {
		h.hooks.OnModelEnd(ctx, step, resp, err)
	}
	metricAttrs := append([]common.Attr{common.StringAttr("gen_ai.operation.name", "chat")}, h.modelAttrs()...)
	h.observer.Histogram(ctx, "gen_ai.client.operation.duration", duration, metricAttrs...)
	if err != nil {
		span.RecordError(err)
		h.log.Error("AGENT_MODEL", err)
		return resp, err
	}
	span.SetAttributes(
		common.IntAttr("gen_ai.usage.input_tokens", resp.Usage.InputTokens),
		common.IntAttr("gen_ai.usage.output_tokens", resp.Usage.OutputTokens),
		common.IntAttr("agent.tool_calls", len(resp.Message.ToolCalls)),
	)
	if resp.StopReason != "" {
		span.SetAttributes(common.Attr{Key: "gen_ai.response.finish_reasons", Value: []string{resp.StopReason}})
	}
	if h.capture && resp.Message.Content != "" {
		span.SetAttributes(common.StringAttr("gen_ai.output.messages", truncate(resp.Message.Content)))
	}
	h.observer.Histogram(ctx, "gen_ai.client.token.usage", float64(resp.Usage.InputTokens),
		append(metricAttrs, common.StringAttr("gen_ai.token.type", "input"))...)
	h.observer.Histogram(ctx, "gen_ai.client.token.usage", float64(resp.Usage.OutputTokens),
		append(metricAttrs, common.StringAttr("gen_ai.token.type", "output"))...)
	return resp, nil
}

func (h *Harness) save(ctx context.Context, sessionID string, messages []Message) error {
	if h.memory == nil || sessionID == "" {
		return nil
	}
	ctx, span := h.observer.Start(ctx, "agent.memory.save",
		common.StringAttr("gen_ai.conversation.id", sessionID),
		common.IntAttr("agent.memory.messages", len(messages)))
	defer span.End()
	if err := h.memory.Save(ctx, sessionID, messages); err != nil {
		span.RecordError(err)
		h.log.Error("AGENT_MEMORY_SAVE", err)
		return err
	}
	return nil
}

func (h *Harness) callTool(ctx context.Context, call ToolCall) Message {
	attrs := []common.Attr{
		common.StringAttr("gen_ai.operation.name", "execute_tool"),
		common.StringAttr("gen_ai.tool.name", call.Name),
		common.StringAttr("gen_ai.tool.call.id", call.ID),
	}
	if h.capture {
		attrs = append(attrs, common.StringAttr("gen_ai.tool.call.arguments", truncate(string(call.Arguments))))
	}
	ctx, span := h.observer.Start(ctx, h.spanName("execute_tool", call.Name), attrs...)
	defer span.End()
	tool, exists := h.tools[call.Name]
	if !exists {
		err := fmt.Errorf("unknown tool %q", call.Name)
		span.RecordError(err)
		return Message{Role: RoleTool, ToolCallID: call.ID, IsError: true, Content: err.Error()}
	}
	if h.approval != nil {
		approved, err := h.approval(ctx, call)
		if err != nil {
			span.RecordError(err)
			h.log.Error("AGENT_APPROVAL", err)
			return Message{Role: RoleTool, ToolCallID: call.ID, IsError: true,
				Content: "approval failed: " + err.Error()}
		}
		if !approved {
			span.SetAttributes(common.BoolAttr("agent.tool.denied", true))
			h.log.Out("AGENT_TOOL_DENIED", call.Name)
			return Message{Role: RoleTool, ToolCallID: call.ID, IsError: true,
				Content: "tool call denied by policy"}
		}
	}
	if h.hooks.OnToolStart != nil {
		h.hooks.OnToolStart(ctx, call)
	}
	toolCtx := ctx
	var cancel context.CancelFunc
	if h.toolTimeout > 0 {
		toolCtx, cancel = context.WithTimeout(ctx, h.toolTimeout)
		defer cancel()
	}
	output, err := tool.Call(toolCtx, call.Arguments)
	if h.hooks.OnToolEnd != nil {
		h.hooks.OnToolEnd(ctx, call, output, err)
	}
	if err != nil {
		span.RecordError(err)
		h.log.Error("AGENT_TOOL", err)
		return Message{Role: RoleTool, ToolCallID: call.ID, IsError: true, Content: err.Error()}
	}
	if h.capture {
		span.SetAttributes(common.StringAttr("gen_ai.tool.call.result", truncate(output)))
	}
	return Message{Role: RoleTool, ToolCallID: call.ID, Content: output}
}

// RunInto runs one input and decodes the final answer as JSON into out.
// ctx can be nil.
func (h *Harness) RunInto(ctx context.Context, input string, out interface{}) error {
	if out == nil {
		err := errors.New("agent out must be a non-nil pointer")
		h.log.Error("AGENT_RUN", err)
		return err
	}
	result, err := h.Run(ctx, input)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(result.Text), out); err != nil {
		h.log.Error("AGENT_RUN", err)
		return err
	}
	return nil
}

// AsTool wraps a harness as a tool, so agents compose as subagents. The
// tool input is {"input": "..."} and the output is the final answer text.
func AsTool(name, description string, harness *Harness) Tool {
	return FuncTool{
		ToolName:        name,
		ToolDescription: description,
		ToolSchema:      json.RawMessage(`{"type":"object","properties":{"input":{"type":"string"}},"required":["input"]}`),
		Fn: func(ctx context.Context, arguments json.RawMessage) (string, error) {
			var in struct {
				Input string `json:"input"`
			}
			if err := json.Unmarshal(arguments, &in); err != nil {
				return "", err
			}
			result, err := harness.Run(ctx, in.Input)
			if err != nil {
				return "", err
			}
			return result.Text, nil
		},
	}
}
