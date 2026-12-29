package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"

	"github.com/kelchy/go-lib/agent"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
)

// WithResponsesAPI opts into stateless Responses on the configured endpoint.
// It is already selected for DefaultModel. Reasoning and message phases travel
// through Message.ProviderData; no server-side conversation is retained.
func WithResponsesAPI() Option {
	return func(c *config) { c.responsesAPI = true }
}

const responsesFormat = "openai.responses.v1"

type responsesEnvelope struct {
	Format string            `json:"format"`
	Model  string            `json:"model"`
	Host   string            `json:"host"`
	Output []json.RawMessage `json:"output"`
}

func responseHost(base string) string {
	if base == "" {
		base = os.Getenv("OPENAI_BASE_URL")
	}
	if base == "" {
		base = "https://api.openai.com/v1/"
	}
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return u.Host
}

func (c *Client) responsesParams(req agent.Request) (responses.ResponseNewParams, error) {
	params := responses.ResponseNewParams{
		Model: shared.ResponsesModel(c.model), Store: param.NewOpt(false),
		MaxOutputTokens: param.NewOpt(c.maxTokens),
	}
	if c.temperature != nil {
		params.Temperature = param.NewOpt(*c.temperature)
	}
	if c.reasoningEffort != "" {
		params.Reasoning = shared.ReasoningParam{Effort: shared.ReasoningEffort(c.reasoningEffort)}
	}
	var input responses.ResponseInputParam
	messageItem := func(role agent.Role, text string) responses.ResponseInputItemUnionParam {
		return responses.ResponseInputItemUnionParam{OfMessage: &responses.EasyInputMessageParam{
			Role:    responses.EasyInputMessageRole(role),
			Content: responses.EasyInputMessageContentUnionParam{OfString: param.NewOpt(text)},
		}}
	}
	if req.System != "" {
		input = append(input, messageItem(agent.RoleSystem, req.System))
	}
	turns := 0
	for _, message := range req.Messages {
		// Keep Chat's validation and error wording, including argument JSON.
		if _, err := toMessageParam(message); err != nil {
			return responses.ResponseNewParams{}, err
		}
		if message.Role != agent.RoleSystem {
			turns++
		}
		switch message.Role {
		case agent.RoleTool:
			input = append(input, responses.ResponseInputItemUnionParam{
				OfFunctionCallOutput: &responses.ResponseInputItemFunctionCallOutputParam{
					CallID: param.NewOpt(message.ToolCallID),
					Output: responses.ResponseInputItemFunctionCallOutputOutputUnionParam{OfString: param.NewOpt(message.Content)},
				},
			})
		case agent.RoleAssistant:
			if replay := c.replayResponses(message); replay != nil {
				input = append(input, replay...)
				continue
			}
			if message.Content != "" || len(message.ToolCalls) == 0 {
				input = append(input, messageItem(message.Role, message.Content))
			}
			for _, call := range message.ToolCalls {
				arguments := string(call.Arguments)
				if arguments == "" {
					arguments = "{}"
				}
				input = append(input, responses.ResponseInputItemUnionParam{
					OfFunctionCall: &responses.ResponseFunctionToolCallParam{
						CallID: call.ID, Name: call.Name, Arguments: arguments,
					},
				})
			}
		default:
			input = append(input, messageItem(message.Role, message.Content))
		}
	}
	if turns == 0 {
		return responses.ResponseNewParams{}, errors.New("openai request must contain a user or assistant message")
	}
	params.Input.OfInputItemList = input
	for _, tool := range req.Tools {
		converted, err := toToolParam(tool)
		if err != nil {
			return responses.ResponseNewParams{}, err
		}
		params.Tools = append(params.Tools, responses.ToolUnionParam{OfFunction: &responses.FunctionToolParam{
			Name: tool.Name, Description: param.NewOpt(tool.Description),
			Parameters: converted.OfFunction.Function.Parameters, Strict: param.NewOpt(false),
		}})
	}
	return params, nil
}

func (c *Client) replayResponses(message agent.Message) responses.ResponseInputParam {
	var envelope responsesEnvelope
	if json.Unmarshal(message.ProviderData, &envelope) != nil ||
		envelope.Format != responsesFormat || envelope.Model != c.model || envelope.Host != c.responsesHost {
		return nil
	}
	for _, raw := range envelope.Output {
		var header struct{ Type string }
		if json.Unmarshal(raw, &header) != nil || header.Type == "" {
			return nil
		}
		switch header.Type {
		case "reasoning", "message", "function_call":
			// The SDK decoder tolerates wrong JSON types too. Reject corrupt
			// known fields before comparing; leave future item types opaque.
			var fields struct {
				Phase, Name, Arguments string
				CallID                 string `json:"call_id"`
				EncryptedContent       string `json:"encrypted_content"`
				Content                []struct{ Type, Text, Refusal string }
			}
			if json.Unmarshal(raw, &fields) != nil {
				return nil
			}
		}
	}
	var output []responses.ResponseOutputItemUnion
	raw, _ := json.Marshal(envelope.Output)
	// The envelope already validated the JSON; the SDK tolerates unknown items.
	_ = json.Unmarshal(raw, &output)
	derived, _, _ := responsesMessage(output)
	if derived.Content != message.Content || !slices.EqualFunc(derived.ToolCalls, message.ToolCalls, func(a, b agent.ToolCall) bool {
		return a.ID == b.ID && a.Name == b.Name && bytes.Equal(a.Arguments, b.Arguments) && bytes.Equal(a.Signature, b.Signature)
	}) {
		return nil
	}
	var input responses.ResponseInputParam
	for _, item := range envelope.Output {
		input = append(input, param.Override[responses.ResponseInputItemUnionParam](item))
	}
	return input
}

func responsesMessage(output []responses.ResponseOutputItemUnion) (agent.Message, bool, bool) {
	message := agent.Message{Role: agent.RoleAssistant}
	carry, refusal := false, false
	for _, item := range output {
		switch item.Type {
		case "reasoning":
			carry = true
		case "message":
			carry = carry || item.Phase != ""
			for _, part := range item.Content {
				switch part.Type {
				case "output_text":
					message.Content += part.Text
				case "refusal":
					message.Content += part.Refusal
					refusal = true
				}
			}
		case "function_call":
			arguments := item.Arguments.OfString
			if arguments == "" {
				arguments = "{}"
			}
			message.ToolCalls = append(message.ToolCalls, agent.ToolCall{
				ID: item.CallID, Name: item.Name, Arguments: json.RawMessage(arguments),
			})
		}
	}
	return message, carry, refusal
}

func (c *Client) responsesResult(result *responses.Response) (agent.Response, error) {
	message, carry, refusal := responsesMessage(result.Output)
	response := agent.Response{Message: message, Usage: agent.Usage{
		InputTokens: int(result.Usage.InputTokens), OutputTokens: int(result.Usage.OutputTokens),
	}}
	if result.Status != "completed" {
		response.Message.ToolCalls = nil
		switch result.Status {
		case "incomplete":
			reason := result.IncompleteDetails.Reason
			if reason == "max_output_tokens" && message.Content != "" && len(message.ToolCalls) == 0 {
				response.StopReason = "length"
				return response, nil
			}
			return response, fmt.Errorf("openai response incomplete: %s", reason)
		case "failed":
			return response, fmt.Errorf("openai response failed: %s: %s", result.Error.Code, result.Error.Message)
		default:
			return response, fmt.Errorf("openai response not completed: %s", result.Status)
		}
	}
	response.StopReason = "stop"
	if len(message.ToolCalls) > 0 {
		response.StopReason = "tool_calls"
	}
	if refusal {
		response.StopReason = "refusal"
	}
	if carry {
		envelope := responsesEnvelope{Format: responsesFormat, Model: c.model, Host: c.responsesHost}
		for _, item := range result.Output {
			envelope.Output = append(envelope.Output, json.RawMessage(item.RawJSON()))
		}
		// SDK output is valid JSON, so this envelope cannot fail to marshal.
		response.Message.ProviderData, _ = json.Marshal(envelope)
	}
	return response, nil
}

func (c *Client) completeResponses(ctx context.Context, req agent.Request, onDelta func(string) error, streaming bool) (agent.Response, error) {
	params, err := c.responsesParams(req)
	if err != nil {
		return agent.Response{}, err
	}
	if !streaming {
		result, err := c.sdk.Responses.New(ctx, params)
		if err != nil {
			return agent.Response{}, err
		}
		return c.responsesResult(result)
	}
	stream := c.sdk.Responses.NewStreaming(ctx, params).WithEventsMode()
	defer func() { _ = stream.Close() }()
	done := map[int64]responses.ResponseOutputItemUnion{}
	for stream.Next() {
		event := stream.Current()
		switch event.Type {
		case "response.output_text.delta", "response.refusal.delta":
			if onDelta != nil && event.Delta != "" {
				if err := onDelta(event.Delta); err != nil {
					return agent.Response{}, err
				}
			}
		case "response.output_item.done":
			done[event.OutputIndex] = event.Item
		case "response.completed", "response.incomplete", "response.failed":
			if len(event.Response.Output) == 0 {
				for _, index := range slices.Sorted(maps.Keys(done)) {
					event.Response.Output = append(event.Response.Output, done[index])
				}
			}
			return c.responsesResult(&event.Response)
		case "error":
			return agent.Response{}, fmt.Errorf("openai response stream error: %s: %s", event.Code, event.Message)
		}
	}
	if err := stream.Err(); err != nil {
		return agent.Response{}, err
	}
	return agent.Response{}, errors.New("openai response stream ended without a terminal event")
}
