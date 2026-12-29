// Package gemini is the Gemini connector for the agent harness: it
// implements agent.Model over the Gemini generateContent API, so a
// project plugs a Gemini model into agent.New like any other provider.
// Provider connectors are packages inside the agent module with the same
// shape — New(apiKey, model, opts...) returning an agent.Model — opt-in
// by import like agent/anthropic, agent/openai and agent/mcp, so
// choosing Anthropic, OpenAI, Gemini, or a combination is a constructor
// choice, not a harness change:
//
//	model, err := anthropic.New("", "claude-sonnet-4-5") // either
//	model, err := openai.New("", "gpt-5.4-mini")                // or
//	model, err := gemini.New("", "gemini-3.5-flash-lite")     // or
//	harness, err := agent.New(model, ...)                // same harness
//
// This is the text connector. Gemini Live (speech-to-speech) is a voice
// transport, not a Model, and belongs with the voice layer when it is
// built; nothing here owns transport, session or call state. A voice or
// chat server composes this with the harness, MCP tools and
// observability.
//
// Logging follows the other modules: uppercase AGENT_GEMINI_* scopes
// through github.com/kelchy/go-lib/log.
package gemini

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
	"google.golang.org/genai"
)

// DefaultModel is the model New uses when model is empty, so a
// project only names a model in code when it wants a different one.
const DefaultModel = "gemini-3.5-flash-lite"

// Client is a Gemini-backed agent.Model. It is safe for concurrent
// use; per-conversation state lives in the harness, not here.
type Client struct {
	sdk         *genai.Client
	model       string
	maxTokens   int32
	temperature *float32
	log         log.Log
}

var _ agent.Model = (*Client)(nil)

// newSDKClient is a seam for tests: genai.NewClient only fails on
// configuration this constructor has already validated.
var newSDKClient = genai.NewClient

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

// WithMaxTokens caps output tokens per completion (default 4096). It is
// sent as maxOutputTokens.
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

// New constructs the Gemini connector for model. An empty model
// uses DefaultModel; an empty apiKey falls back to GEMINI_API_KEY,
// then GOOGLE_API_KEY, the two variables the Gen AI SDK reads.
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
		apiKey = os.Getenv("GEMINI_API_KEY")
	}
	if apiKey == "" {
		apiKey = os.Getenv("GOOGLE_API_KEY")
	}
	if apiKey == "" {
		err = errors.New("gemini api key must not be empty")
		l.Error("AGENT_GEMINI_NEW", err)
		return nil, err
	}
	if strings.TrimSpace(model) == "" {
		model = DefaultModel
	}
	if cfg.maxTokens <= 0 {
		err = errors.New("gemini max tokens must be positive")
		l.Error("AGENT_GEMINI_NEW", err)
		return nil, err
	}
	sdk, err := newSDKClient(context.Background(), &genai.ClientConfig{
		APIKey:     apiKey,
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: cfg.httpClient,
		HTTPOptions: genai.HTTPOptions{
			BaseURL: cfg.baseURL,
		},
	})
	if err != nil {
		l.Error("AGENT_GEMINI_NEW", err)
		return nil, err
	}
	client := &Client{
		sdk:       sdk,
		model:     model,
		maxTokens: int32(cfg.maxTokens),
		log:       l,
	}
	if cfg.temperature != nil {
		temperature := float32(*cfg.temperature)
		client.temperature = &temperature
	}
	return client, nil
}

// Model returns the configured model name.
func (c *Client) Model() string { return c.model }

// Complete runs one model invocation, converting the harness request to
// generateContent and the reply back, including tool calls. ctx can be
// nil.
func (c *Client) Complete(ctx context.Context, req agent.Request) (agent.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	contents, genConfig, err := c.request(req)
	if err != nil {
		c.log.Error("AGENT_GEMINI_COMPLETE", err)
		return agent.Response{}, err
	}
	resp, err := c.sdk.Models.GenerateContent(ctx, c.model, contents, genConfig)
	if err != nil {
		c.log.Error("AGENT_GEMINI_COMPLETE", err)
		return agent.Response{}, err
	}
	return toResponse(resp), nil
}

// CompleteStream is Complete with text deltas delivered to onDelta as
// they arrive, for transports that speak incrementally (voice). The full
// Response is still returned, with usage from the final chunk that
// carries it. onDelta can be nil. ctx can be nil.
func (c *Client) CompleteStream(ctx context.Context, req agent.Request, onDelta func(string) error) (agent.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	contents, genConfig, err := c.request(req)
	if err != nil {
		c.log.Error("AGENT_GEMINI_STREAM", err)
		return agent.Response{}, err
	}
	response := agent.Response{Message: agent.Message{Role: agent.RoleAssistant}}
	var text strings.Builder
	for chunk, err := range c.sdk.Models.GenerateContentStream(ctx, c.model, contents, genConfig) {
		if err != nil {
			c.log.Error("AGENT_GEMINI_STREAM", err)
			return agent.Response{}, err
		}
		part := toResponse(chunk)
		if part.Message.Content != "" {
			text.WriteString(part.Message.Content)
			if onDelta != nil {
				if err := onDelta(part.Message.Content); err != nil {
					c.log.Error("AGENT_GEMINI_STREAM", err)
					return agent.Response{}, err
				}
			}
		}
		response.Message.ToolCalls = append(response.Message.ToolCalls, part.Message.ToolCalls...)
		if part.StopReason != "" {
			response.StopReason = part.StopReason
		}
		if chunk.UsageMetadata != nil {
			response.Usage = part.Usage
		}
	}
	response.Message.Content = text.String()
	return response, nil
}

func (c *Client) request(req agent.Request) ([]*genai.Content, *genai.GenerateContentConfig, error) {
	genConfig := &genai.GenerateContentConfig{
		MaxOutputTokens: c.maxTokens,
		Temperature:     c.temperature,
	}
	var system []string
	if req.System != "" {
		system = append(system, req.System)
	}
	// Gemini function responses are matched by name as well as id, and
	// the harness tool message carries only the call id, so remember
	// the name each earlier assistant tool call used.
	toolNames := map[string]string{}
	var contents []*genai.Content
	turns := 0
	for _, message := range req.Messages {
		if message.Role == agent.RoleSystem {
			system = append(system, message.Content)
			continue
		}
		converted, err := toContent(message, toolNames)
		if err != nil {
			return nil, nil, err
		}
		turns++
		contents = append(contents, converted)
	}
	if turns == 0 {
		return nil, nil, errors.New("gemini request must contain a user or assistant message")
	}
	if len(system) > 0 {
		genConfig.SystemInstruction = &genai.Content{
			Parts: []*genai.Part{{Text: strings.Join(system, "\n\n")}},
		}
	}
	if len(req.Tools) > 0 {
		declarations := make([]*genai.FunctionDeclaration, 0, len(req.Tools))
		for _, tool := range req.Tools {
			declaration, err := toDeclaration(tool)
			if err != nil {
				return nil, nil, err
			}
			declarations = append(declarations, declaration)
		}
		genConfig.Tools = []*genai.Tool{{FunctionDeclarations: declarations}}
	}
	return contents, genConfig, nil
}

func toContent(message agent.Message, toolNames map[string]string) (*genai.Content, error) {
	switch message.Role {
	case agent.RoleUser:
		return &genai.Content{
			Role:  genai.RoleUser,
			Parts: []*genai.Part{{Text: message.Content}},
		}, nil
	case agent.RoleAssistant:
		content := &genai.Content{Role: genai.RoleModel}
		if message.Content != "" {
			content.Parts = append(content.Parts, &genai.Part{Text: message.Content})
		}
		for i, call := range message.ToolCalls {
			args := map[string]any{}
			if len(call.Arguments) > 0 {
				if err := json.Unmarshal(call.Arguments, &args); err != nil {
					return nil, fmt.Errorf("gemini tool call %q arguments: %w", call.Name, err)
				}
			}
			toolNames[call.ID] = call.Name
			signature := call.Signature
			if i == 0 && len(signature) == 0 {
				// An unsigned first call — made by another
				// provider, or stored before signatures were
				// carried — gets a placeholder thought signature
				// so Gemini continues that history instead of
				// rejecting the request. Only the first call of
				// a turn is validated, so later calls keep their
				// shape.
				signature = []byte("skip_thought_signature_validator")
			}
			content.Parts = append(content.Parts, &genai.Part{
				FunctionCall:     &genai.FunctionCall{ID: call.ID, Name: call.Name, Args: args},
				ThoughtSignature: signature,
			})
		}
		if len(content.Parts) == 0 {
			content.Parts = append(content.Parts, &genai.Part{Text: ""})
		}
		return content, nil
	case agent.RoleTool:
		// Gemini has an explicit error channel: a failed tool sends
		// {"error": ...}, a successful one {"output": ...}.
		response := map[string]any{"output": message.Content}
		if message.IsError {
			response = map[string]any{"error": message.Content}
		}
		name := toolNames[message.ToolCallID]
		if name == "" {
			name = message.ToolCallID
		}
		return &genai.Content{
			Role: genai.RoleUser,
			Parts: []*genai.Part{{
				FunctionResponse: &genai.FunctionResponse{
					ID:       message.ToolCallID,
					Name:     name,
					Response: response,
				},
			}},
		}, nil
	default:
		return nil, fmt.Errorf("gemini unsupported message role %q", message.Role)
	}
}

func toDeclaration(tool agent.ToolSpec) (*genai.FunctionDeclaration, error) {
	parameters := map[string]any{"type": "object", "properties": map[string]any{}}
	if len(tool.Schema) > 0 {
		if err := json.Unmarshal(tool.Schema, &parameters); err != nil {
			return nil, fmt.Errorf("gemini tool %q schema: %w", tool.Name, err)
		}
	}
	return &genai.FunctionDeclaration{
		Name:                 tool.Name,
		Description:          tool.Description,
		ParametersJsonSchema: parameters,
	}, nil
}

func toResponse(resp *genai.GenerateContentResponse) agent.Response {
	response := agent.Response{Message: agent.Message{Role: agent.RoleAssistant}}
	if resp.UsageMetadata != nil {
		response.Usage = agent.Usage{
			InputTokens:  int(resp.UsageMetadata.PromptTokenCount),
			OutputTokens: int(resp.UsageMetadata.CandidatesTokenCount),
		}
	}
	if len(resp.Candidates) == 0 || resp.Candidates[0].Content == nil {
		return response
	}
	candidate := resp.Candidates[0]
	response.StopReason = string(candidate.FinishReason)
	var text strings.Builder
	for _, part := range candidate.Content.Parts {
		if part.Thought {
			continue
		}
		text.WriteString(part.Text)
		if part.FunctionCall == nil {
			continue
		}
		arguments, _ := json.Marshal(part.FunctionCall.Args)
		if len(arguments) == 0 || string(arguments) == "null" {
			arguments = json.RawMessage(`{}`)
		}
		id := part.FunctionCall.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", len(response.Message.ToolCalls)+1)
		}
		response.Message.ToolCalls = append(response.Message.ToolCalls, agent.ToolCall{
			ID:        id,
			Name:      part.FunctionCall.Name,
			Arguments: arguments,
			// Gemini requires the thought signature echoed back with
			// the function call in the next turn, or it rejects the
			// request; carry it opaquely on the tool call.
			Signature: part.ThoughtSignature,
		})
	}
	response.Message.Content = text.String()
	return response
}
