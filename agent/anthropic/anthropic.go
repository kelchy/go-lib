// Package anthropic is the Anthropic connector for the agent harness: it
// implements agent.Model over the Anthropic Messages API, so a project
// plugs Claude into agent.New like any other provider. Provider connectors
// are packages inside the agent module with the same shape —
// New(apiKey, model, opts...) returning an agent.Model — opt-in by import
// like agent/mcp, so swapping Anthropic for OpenAI later is a constructor
// change, not a harness change.
//
// This is a library, not a server: it owns no transport, session or call
// state. A voice or chat server composes it with the harness, MCP tools
// and observability.
//
// Logging follows the other modules: uppercase AGENT_ANTHROPIC_* scopes
// through github.com/kelchy/go-lib/log.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/log"
)

// DefaultModel is the model New uses when model is empty, so a
// project only names a model in code when it wants a different one.
const DefaultModel = "claude-sonnet-4-5"

// Client is an Anthropic-backed agent.Model. It is safe for concurrent
// use; per-conversation state lives in the harness, not here.
type Client struct {
	sdk         sdk.Client
	model       string
	maxTokens   int64
	temperature *float64
	log         log.Log
}

var _ agent.Model = (*Client)(nil)

type config struct {
	baseURL     string
	maxTokens   int64
	temperature *float64
	httpClient  *http.Client
	logType     string
}

// Option configures a Client at construction. Every provider connector
// exposes the same option shapes.
type Option func(*config)

// WithBaseURL overrides the API base URL (proxies, gateways, tests).
func WithBaseURL(url string) Option {
	return func(c *config) { c.baseURL = url }
}

// WithMaxTokens caps output tokens per completion (default 4096).
func WithMaxTokens(maxTokens int64) Option {
	return func(c *config) { c.maxTokens = maxTokens }
}

// WithTemperature sets sampling temperature.
func WithTemperature(temperature float64) Option {
	return func(c *config) { c.temperature = &temperature }
}

// WithHTTPClient uses a custom HTTP client (timeouts, transport policy).
func WithHTTPClient(client *http.Client) Option {
	return func(c *config) { c.httpClient = client }
}

// WithLogger changes the logger mode.
func WithLogger(logType string) Option {
	return func(c *config) { c.logType = logType }
}

// New constructs the Anthropic connector for model. An empty model
// uses DefaultModel; an empty apiKey falls back to ANTHROPIC_API_KEY.
func New(apiKey, model string, opts ...Option) (*Client, error) {
	cfg := config{maxTokens: 4096}
	for _, opt := range opts {
		opt(&cfg)
	}
	l, err := log.New(cfg.logType)
	if err != nil {
		return nil, err
	}
	if apiKey == "" {
		apiKey = os.Getenv("ANTHROPIC_API_KEY")
	}
	if apiKey == "" {
		err = errors.New("anthropic api key must not be empty")
		l.Error("AGENT_ANTHROPIC_NEW", err)
		return nil, err
	}
	if strings.TrimSpace(model) == "" {
		model = DefaultModel
	}
	if cfg.maxTokens <= 0 {
		err = errors.New("anthropic max tokens must be positive")
		l.Error("AGENT_ANTHROPIC_NEW", err)
		return nil, err
	}
	sdkOpts := []option.RequestOption{option.WithAPIKey(apiKey)}
	if cfg.baseURL != "" {
		sdkOpts = append(sdkOpts, option.WithBaseURL(cfg.baseURL))
	}
	if cfg.httpClient != nil {
		sdkOpts = append(sdkOpts, option.WithHTTPClient(cfg.httpClient))
	}
	return &Client{
		sdk:         sdk.NewClient(sdkOpts...),
		model:       model,
		maxTokens:   cfg.maxTokens,
		temperature: cfg.temperature,
		log:         l,
	}, nil
}

// Model returns the configured model name.
func (c *Client) Model() string { return c.model }

// Complete runs one model invocation, converting the harness request to
// the Messages API and the reply back, including tool calls. ctx can be
// nil.
func (c *Client) Complete(ctx context.Context, req agent.Request) (agent.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	params, err := c.params(req)
	if err != nil {
		c.log.Error("AGENT_ANTHROPIC_COMPLETE", err)
		return agent.Response{}, err
	}
	message, err := c.sdk.Messages.New(ctx, params)
	if err != nil {
		c.log.Error("AGENT_ANTHROPIC_COMPLETE", err)
		return agent.Response{}, err
	}
	return toResponse(message), nil
}

// CompleteStream is Complete with text deltas delivered to onDelta as
// they arrive, for transports that speak incrementally (voice). The full
// Response is still returned. onDelta can be nil. ctx can be nil.
func (c *Client) CompleteStream(ctx context.Context, req agent.Request, onDelta func(string) error) (agent.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	params, err := c.params(req)
	if err != nil {
		c.log.Error("AGENT_ANTHROPIC_STREAM", err)
		return agent.Response{}, err
	}
	stream := c.sdk.Messages.NewStreaming(ctx, params)
	message := sdk.Message{}
	for stream.Next() {
		event := stream.Current()
		if err := message.Accumulate(event); err != nil {
			c.log.Error("AGENT_ANTHROPIC_STREAM", err)
			return agent.Response{}, err
		}
		if onDelta != nil && event.Type == "content_block_delta" && event.Delta.Text != "" {
			if err := onDelta(event.Delta.Text); err != nil {
				c.log.Error("AGENT_ANTHROPIC_STREAM", err)
				return agent.Response{}, err
			}
		}
	}
	if err := stream.Err(); err != nil {
		c.log.Error("AGENT_ANTHROPIC_STREAM", err)
		return agent.Response{}, err
	}
	return toResponse(&message), nil
}

func (c *Client) params(req agent.Request) (sdk.MessageNewParams, error) {
	params := sdk.MessageNewParams{
		Model:     sdk.Model(c.model),
		MaxTokens: c.maxTokens,
	}
	if c.temperature != nil {
		params.Temperature = param.NewOpt(*c.temperature)
	}
	if req.System != "" {
		params.System = append(params.System, sdk.TextBlockParam{Text: req.System})
	}
	for _, message := range uniqueToolIDs(req.Messages) {
		converted, system, err := toMessageParam(message)
		if err != nil {
			return sdk.MessageNewParams{}, err
		}
		if system != "" {
			params.System = append(params.System, sdk.TextBlockParam{Text: system})
			continue
		}
		params.Messages = append(params.Messages, converted)
	}
	if len(params.Messages) == 0 {
		return sdk.MessageNewParams{}, errors.New("anthropic request must contain a user or assistant message")
	}
	for _, tool := range req.Tools {
		converted, err := toToolParam(tool)
		if err != nil {
			return sdk.MessageNewParams{}, err
		}
		params.Tools = append(params.Tools, converted)
	}
	return params, nil
}

// toolIDChars are the characters Anthropic accepts in a tool_use id.
var toolIDChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// uniqueToolIDs returns messages with every tool call ID unique and made of
// characters Anthropic accepts, renaming each tool result with its call.
// Other providers' histories may repeat IDs (Gemini numbers calls per
// response: call_1, call_2, ...), which a request to Anthropic rejects.
// messages is not modified.
func uniqueToolIDs(messages []agent.Message) []agent.Message {
	out := make([]agent.Message, len(messages))
	seen := map[string]bool{}
	renamed := map[string]string{} // the latest assistant message's calls
	for i, message := range messages {
		out[i] = message
		switch message.Role {
		case agent.RoleAssistant:
			if len(message.ToolCalls) == 0 {
				continue
			}
			renamed = map[string]string{}
			calls := make([]agent.ToolCall, len(message.ToolCalls))
			for j, call := range message.ToolCalls {
				base := toolIDChars.ReplaceAllString(call.ID, "_")
				if base == "" {
					base = "call"
				}
				id := base
				for n := 2; seen[id]; n++ {
					id = fmt.Sprintf("%s_%d", base, n)
				}
				seen[id] = true
				renamed[call.ID] = id
				call.ID = id
				calls[j] = call
			}
			out[i].ToolCalls = calls
		case agent.RoleTool:
			if id, ok := renamed[message.ToolCallID]; ok {
				out[i].ToolCallID = id
			}
		}
	}
	return out
}

func toMessageParam(message agent.Message) (sdk.MessageParam, string, error) {
	switch message.Role {
	case agent.RoleSystem:
		return sdk.MessageParam{}, message.Content, nil
	case agent.RoleUser:
		return sdk.NewUserMessage(sdk.NewTextBlock(message.Content)), "", nil
	case agent.RoleAssistant:
		var blocks []sdk.ContentBlockParamUnion
		if message.Content != "" {
			blocks = append(blocks, sdk.NewTextBlock(message.Content))
		}
		for _, call := range message.ToolCalls {
			var input interface{} = map[string]interface{}{}
			if len(call.Arguments) > 0 {
				if err := json.Unmarshal(call.Arguments, &input); err != nil {
					return sdk.MessageParam{}, "", fmt.Errorf("anthropic tool call %q arguments: %w", call.Name, err)
				}
			}
			blocks = append(blocks, sdk.NewToolUseBlock(call.ID, input, call.Name))
		}
		if len(blocks) == 0 {
			blocks = append(blocks, sdk.NewTextBlock(""))
		}
		return sdk.NewAssistantMessage(blocks...), "", nil
	case agent.RoleTool:
		return sdk.NewUserMessage(sdk.NewToolResultBlock(message.ToolCallID, message.Content, message.IsError)), "", nil
	default:
		return sdk.MessageParam{}, "", fmt.Errorf("anthropic unsupported message role %q", message.Role)
	}
}

func toToolParam(tool agent.ToolSpec) (sdk.ToolUnionParam, error) {
	schema := sdk.ToolInputSchemaParam{}
	if len(tool.Schema) > 0 {
		var raw map[string]interface{}
		if err := json.Unmarshal(tool.Schema, &raw); err != nil {
			return sdk.ToolUnionParam{}, fmt.Errorf("anthropic tool %q schema: %w", tool.Name, err)
		}
		if properties, ok := raw["properties"]; ok {
			schema.Properties = properties
			delete(raw, "properties")
		}
		if required, ok := raw["required"].([]interface{}); ok {
			for _, name := range required {
				if s, ok := name.(string); ok {
					schema.Required = append(schema.Required, s)
				}
			}
			delete(raw, "required")
		}
		delete(raw, "type")
		if len(raw) > 0 {
			schema.ExtraFields = raw
		}
	}
	return sdk.ToolUnionParam{OfTool: &sdk.ToolParam{
		Name:        tool.Name,
		Description: param.NewOpt(tool.Description),
		InputSchema: schema,
	}}, nil
}

func toResponse(message *sdk.Message) agent.Response {
	var text strings.Builder
	var calls []agent.ToolCall
	for _, block := range message.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "tool_use":
			arguments := block.Input
			if len(arguments) == 0 {
				arguments = json.RawMessage(`{}`)
			}
			calls = append(calls, agent.ToolCall{ID: block.ID, Name: block.Name, Arguments: arguments})
		}
	}
	return agent.Response{
		Message: agent.Message{
			Role:      agent.RoleAssistant,
			Content:   text.String(),
			ToolCalls: calls,
		},
		Usage: agent.Usage{
			InputTokens:  int(message.Usage.InputTokens),
			OutputTokens: int(message.Usage.OutputTokens),
		},
		StopReason: string(message.StopReason),
	}
}
