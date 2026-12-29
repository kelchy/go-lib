// Package openai is the OpenAI connector for the agent harness: it
// implements agent.Model over Chat Completions or the Responses API, so a
// project plugs an OpenAI model into agent.New like any other provider.
// Provider connectors are packages inside the agent module with the same
// shape — New(apiKey, model, opts...) returning an agent.Model — opt-in
// by import like agent/anthropic and agent/mcp, so choosing Anthropic,
// OpenAI, or both is a constructor choice, not a harness change:
//
//	model, err := anthropic.New("", "claude-sonnet-4-5") // either
//	model, err := openai.New("", "gpt-5.4-mini")                // or
//	harness, err := agent.New(model, ...)                // same harness
//
// An empty model or DefaultModel selects stateless Responses, including
// reasoning replay through Message.ProviderData. Other named models use
// Chat Completions unless WithResponsesAPI is passed. Memory implementations
// must preserve Message.ProviderData for Responses reasoning replay.
//
// This is a library, not a server: it owns no transport, session or call
// state. A voice or chat server composes it with the harness, MCP tools
// and observability.
//
// Logging follows the other modules: uppercase AGENT_OPENAI_* scopes
// through github.com/kelchy/go-lib/log.
package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/log"
	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/shared"
)

// DefaultModel is the model New uses when model is blank. Passing this
// model explicitly also selects Responses, which it requires for tool calls.
// Configured temperature and reasoning effort "none" are still sent, but
// this model rejects them. Name another model to retain Chat Completions.
const DefaultModel = "gpt-6.2-sol"

// Client is an OpenAI-backed agent.Model. It is safe for concurrent
// use; per-conversation state lives in the harness, not here.
type Client struct {
	sdk             sdk.Client
	model           string
	maxTokens       int64
	temperature     *float64
	reasoningEffort string
	responsesAPI    bool
	responsesHost   string
	log             log.Log
}

var _ agent.Model = (*Client)(nil)

type config struct {
	baseURL         string
	maxTokens       int64
	temperature     *float64
	reasoningEffort string
	responsesAPI    bool
	httpClient      *http.Client
	logType         string
}

// Option configures a Client at construction. Every provider connector
// exposes the same option shapes.
type Option func(*config)

// WithBaseURL overrides the API base URL (proxies, gateways, tests).
func WithBaseURL(url string) Option {
	return func(c *config) { c.baseURL = url }
}

// WithMaxTokens caps output tokens, including reasoning, per completion (default 4096). It is
// sent as max_completion_tokens in Chat mode or max_output_tokens in Responses.
func WithMaxTokens(maxTokens int64) Option {
	return func(c *config) { c.maxTokens = maxTokens }
}

// WithTemperature sets sampling temperature.
func WithTemperature(temperature float64) Option {
	return func(c *config) { c.temperature = &temperature }
}

// WithReasoningEffort sets reasoning_effort (Chat) or reasoning.effort
// (Responses) on each request (for
// example "none", "low" or "medium"; supported values are
// model-specific and passed through as given). It is unset by
// default, and an empty value leaves it unset, so current behaviour
// does not change. Some reasoning models refuse function tools on
// Chat Completions unless reasoning_effort is "none"; set that here
// to use such a model with tools through this connector.
func WithReasoningEffort(effort string) Option {
	return func(c *config) { c.reasoningEffort = strings.TrimSpace(effort) }
}

// WithHTTPClient uses a custom HTTP client (timeouts, transport policy).
func WithHTTPClient(client *http.Client) Option {
	return func(c *config) { c.httpClient = client }
}

// WithLogger changes the logger mode.
func WithLogger(logType string) Option {
	return func(c *config) { c.logType = logType }
}

// New constructs the OpenAI connector for model. A blank model uses
// DefaultModel. A trimmed model equal to DefaultModel also selects Responses;
// other named models use Chat Completions unless WithResponsesAPI is passed.
// An empty apiKey falls back to OPENAI_API_KEY. WithBaseURL endpoints must
// support the selected model and API. Configured options pass through as given.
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
		apiKey = os.Getenv("OPENAI_API_KEY")
	}
	if apiKey == "" {
		err = errors.New("openai api key must not be empty")
		l.Error("AGENT_OPENAI_NEW", err)
		return nil, err
	}
	if trimmed := strings.TrimSpace(model); trimmed == "" || trimmed == DefaultModel {
		model = DefaultModel
		cfg.responsesAPI = true
	}
	if cfg.maxTokens <= 0 {
		err = errors.New("openai max tokens must be positive")
		l.Error("AGENT_OPENAI_NEW", err)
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
		sdk:             sdk.NewClient(sdkOpts...),
		model:           model,
		maxTokens:       cfg.maxTokens,
		temperature:     cfg.temperature,
		reasoningEffort: cfg.reasoningEffort,
		responsesAPI:    cfg.responsesAPI,
		responsesHost:   responseHost(cfg.baseURL),
		log:             l,
	}, nil
}

// Model returns the configured model name.
func (c *Client) Model() string { return c.model }

// Complete runs one model invocation, converting the harness request to
// the configured API and the reply back, including tool calls. ctx can be
// nil.
func (c *Client) Complete(ctx context.Context, req agent.Request) (agent.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.responsesAPI {
		resp, err := c.completeResponses(ctx, req, nil, false)
		c.log.Error("AGENT_OPENAI_COMPLETE", err)
		return resp, err
	}
	params, err := c.params(req)
	if err != nil {
		c.log.Error("AGENT_OPENAI_COMPLETE", err)
		return agent.Response{}, err
	}
	completion, err := c.sdk.Chat.Completions.New(ctx, params)
	if err != nil {
		c.log.Error("AGENT_OPENAI_COMPLETE", err)
		return agent.Response{}, err
	}
	return toResponse(completion), nil
}

// CompleteStream is Complete with text deltas delivered to onDelta as
// they arrive, for transports that speak incrementally (voice). The full
// Response is still returned, with usage from the final stream chunk.
// onDelta can be nil. ctx can be nil.
func (c *Client) CompleteStream(ctx context.Context, req agent.Request, onDelta func(string) error) (agent.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.responsesAPI {
		resp, err := c.completeResponses(ctx, req, onDelta, true)
		c.log.Error("AGENT_OPENAI_STREAM", err)
		return resp, err
	}
	params, err := c.params(req)
	if err != nil {
		c.log.Error("AGENT_OPENAI_STREAM", err)
		return agent.Response{}, err
	}
	params.StreamOptions = sdk.ChatCompletionStreamOptionsParam{
		IncludeUsage: param.NewOpt(true),
	}
	stream := c.sdk.Chat.Completions.NewStreaming(ctx, params)
	accumulator := sdk.ChatCompletionAccumulator{}
	for stream.Next() {
		chunk := stream.Current()
		accumulator.AddChunk(chunk)
		if onDelta != nil && len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
			if err := onDelta(chunk.Choices[0].Delta.Content); err != nil {
				c.log.Error("AGENT_OPENAI_STREAM", err)
				return agent.Response{}, err
			}
		}
	}
	if err := stream.Err(); err != nil {
		c.log.Error("AGENT_OPENAI_STREAM", err)
		return agent.Response{}, err
	}
	return toResponse(&accumulator.ChatCompletion), nil
}

func (c *Client) params(req agent.Request) (sdk.ChatCompletionNewParams, error) {
	params := sdk.ChatCompletionNewParams{
		Model:               shared.ChatModel(c.model),
		MaxCompletionTokens: param.NewOpt(c.maxTokens),
	}
	if c.temperature != nil {
		params.Temperature = param.NewOpt(*c.temperature)
	}
	if c.reasoningEffort != "" {
		params.ReasoningEffort = shared.ReasoningEffort(c.reasoningEffort)
	}
	if req.System != "" {
		params.Messages = append(params.Messages, sdk.SystemMessage(req.System))
	}
	turns := 0
	for _, message := range req.Messages {
		converted, err := toMessageParam(message)
		if err != nil {
			return sdk.ChatCompletionNewParams{}, err
		}
		if message.Role != agent.RoleSystem {
			turns++
		}
		params.Messages = append(params.Messages, converted)
	}
	if turns == 0 {
		return sdk.ChatCompletionNewParams{}, errors.New("openai request must contain a user or assistant message")
	}
	for _, tool := range req.Tools {
		converted, err := toToolParam(tool)
		if err != nil {
			return sdk.ChatCompletionNewParams{}, err
		}
		params.Tools = append(params.Tools, converted)
	}
	return params, nil
}

func toMessageParam(message agent.Message) (sdk.ChatCompletionMessageParamUnion, error) {
	switch message.Role {
	case agent.RoleSystem:
		return sdk.SystemMessage(message.Content), nil
	case agent.RoleUser:
		return sdk.UserMessage(message.Content), nil
	case agent.RoleAssistant:
		assistant := sdk.ChatCompletionAssistantMessageParam{}
		assistant.Content.OfString = param.NewOpt(message.Content)
		for _, call := range message.ToolCalls {
			arguments := string(call.Arguments)
			if arguments == "" {
				arguments = "{}"
			}
			if !json.Valid([]byte(arguments)) {
				return sdk.ChatCompletionMessageParamUnion{},
					fmt.Errorf("openai tool call %q arguments: invalid JSON", call.Name)
			}
			assistant.ToolCalls = append(assistant.ToolCalls, sdk.ChatCompletionMessageToolCallUnionParam{
				OfFunction: &sdk.ChatCompletionMessageFunctionToolCallParam{
					ID: call.ID,
					Function: sdk.ChatCompletionMessageFunctionToolCallFunctionParam{
						Name:      call.Name,
						Arguments: arguments,
					},
				},
			})
		}
		return sdk.ChatCompletionMessageParamUnion{OfAssistant: &assistant}, nil
	case agent.RoleTool:
		// Chat Completions tool messages have no is_error flag; the
		// harness already puts the failure text in Content.
		return sdk.ToolMessage(message.Content, message.ToolCallID), nil
	default:
		return sdk.ChatCompletionMessageParamUnion{},
			fmt.Errorf("openai unsupported message role %q", message.Role)
	}
}

func toToolParam(tool agent.ToolSpec) (sdk.ChatCompletionToolUnionParam, error) {
	parameters := shared.FunctionParameters{"type": "object", "properties": map[string]interface{}{}}
	if len(tool.Schema) > 0 {
		if err := json.Unmarshal(tool.Schema, &parameters); err != nil {
			return sdk.ChatCompletionToolUnionParam{},
				fmt.Errorf("openai tool %q schema: %w", tool.Name, err)
		}
	}
	return sdk.ChatCompletionToolUnionParam{
		OfFunction: &sdk.ChatCompletionFunctionToolParam{
			Function: shared.FunctionDefinitionParam{
				Name:        tool.Name,
				Description: param.NewOpt(tool.Description),
				Parameters:  parameters,
			},
		},
	}, nil
}

func toResponse(completion *sdk.ChatCompletion) agent.Response {
	response := agent.Response{
		Message: agent.Message{Role: agent.RoleAssistant},
		Usage: agent.Usage{
			InputTokens:  int(completion.Usage.PromptTokens),
			OutputTokens: int(completion.Usage.CompletionTokens),
		},
	}
	if len(completion.Choices) == 0 {
		return response
	}
	choice := completion.Choices[0]
	response.Message.Content = choice.Message.Content
	response.StopReason = choice.FinishReason
	for _, call := range choice.Message.ToolCalls {
		if call.Type != "" && call.Type != "function" {
			continue
		}
		arguments := json.RawMessage(call.Function.Arguments)
		if len(arguments) == 0 {
			arguments = json.RawMessage(`{}`)
		}
		response.Message.ToolCalls = append(response.Message.ToolCalls, agent.ToolCall{
			ID:        call.ID,
			Name:      call.Function.Name,
			Arguments: arguments,
		})
	}
	return response
}
