# OpenAI Connector
OpenAI provider connector for the agent harness. It implements
`agent.Model` over Chat Completions (the default) or the opt-in
Responses API, including tool calls and streaming text deltas. Chat
Completions remains the default because its message list maps one-to-one
onto the harness conversation (system / user / assistant `tool_calls` / tool
results) and its streaming chunks carry text deltas plus a final usage
chunk, matching `Complete` and `CompleteStream` without server-side
conversation state.

Provider connectors are packages inside the agent module with the same
shape — `New(apiKey, model, opts...)` returning an `agent.Model` —
opt-in by import like `agent/anthropic` and `agent/mcp`, so choosing a
provider is a constructor change, not a harness change. This is a
library, not a server: it owns no transport, session or call state.

Logging uses uppercase `AGENT_OPENAI_*` scopes through the log module.

## Usage
```
      import (
              "github.com/kelchy/go-lib/agent"
              "github.com/kelchy/go-lib/agent/openai"
      )
```
- Construct the connector (empty key falls back to `OPENAI_API_KEY`)
  and plug it into the harness
```
model, e := openai.New("", "gpt-5.4-mini")
harness, e := agent.New(model,
        agent.WithSystemPrompt("You are a support agent."),
        agent.WithTools(...),
        agent.WithObserver(obs),
        agent.WithModelProvider("openai"),
        agent.WithModelName(model.Model()),
)
result, e := harness.RunSession(ctx, sessionID, input)
```
- An empty model uses `DefaultModel` (`gpt-5.4-mini`, which defaults
  to no reasoning effort so Chat Completions tool calls work without
  extra options). Name a model explicitly for a stronger or reasoning
  model, and in production generally: any default will eventually be
  retired by the provider.
- Options: `WithMaxTokens` (default 4096, sent as
  `max_completion_tokens` in Chat mode, `max_output_tokens` in Responses),
  `WithResponsesAPI`, `WithTemperature`,
  `WithReasoningEffort` (unset by default; supported values are
  model-specific, e.g. `"none"`, `"low"`, `"medium"`), `WithBaseURL`
  (proxies/gateways), `WithHTTPClient`, `WithLogger`. Some reasoning
  models refuse function tools on Chat Completions unless
  `reasoning_effort` is `"none"` — set
  `openai.WithReasoningEffort("none")` to use such a model with tools
  through this connector.
- `CompleteStream(ctx, req, onDelta)` delivers text deltas as they
  arrive for transports that speak incrementally (voice), and still
  returns the full `agent.Response` with usage.
- Tool results: Chat Completions tool messages have no `is_error`
  flag, so a failed tool's error text is sent as the tool content.

## Responses API (opt-in)

```go
model, err := openai.New("", "gpt-6.2-astra",
        openai.WithResponsesAPI(),
        openai.WithReasoningEffort("low"),
)
```

The same `Complete`, `CompleteStream` and harness work with either API.
`WithBaseURL("https://gateway.example/api/v1")` selects any provider's
compatible endpoint, including path prefixes; this mode does not require
OpenAI's host. Requests send `store: false`, the full local history and
flat function tools with explicit `strict: false` to preserve optional
schema parameters. They never send `previous_response_id`, `instructions`
or `include`. The system prompt is the first input item with role
`system`, preserving the existing role for compatible vendors and keeping
reusable instructions before history. See the [migration guide](https://developers.openai.com/api/docs/guides/migrate-to-responses)
and [function-calling guide](https://developers.openai.com/api/docs/guides/function-calling).

Completed responses with reasoning items or assistant message phases keep
an opaque versioned envelope in `agent.Message.ProviderData` (`[]byte`,
base64 in message JSON). It contains only the format, model, endpoint host
(with port, without a URL, credentials or path), and ordered raw output
items. Memory must preserve it. Replay includes earlier turns and retains
unknown output items and fields. It applies only when format, model, host,
text and tool calls still match; edited, foreign or corrupt data falls
back to plain text and tool calls. Other connectors ignore the field;
`ToolCall.Signature` is not used for Responses reasoning. Built-in logs
and traces omit this envelope even with content capture enabled.
See the [reasoning guide](https://developers.openai.com/api/docs/guides/reasoning).

`reasoning.effort` and `temperature` are omitted unless configured; configured
values pass through without model-specific adjustments. GPT-6.2 Astra and
Sol require Responses for tool calls, reject reasoning effort `"none"`,
and require omitting `temperature` and `top_p`. Leave temperature unset
for those models; an explicit temperature is still sent, so the provider
can reject it. Consult the [model guide](https://developers.openai.com/api/docs/guides/latest-model/gpt-6.2-astra)
for your chosen model. `DefaultModel` is unchanged.

Text and refusal deltas reach `onDelta`; its error stops and closes the
stream. The terminal event supplies the final response and usage. An empty
terminal output falls back to completed `output_item.done` items in index
order, never unfinished `output_item.added` data. A stream without a
terminal event is an error. See the [streaming guide](https://developers.openai.com/api/docs/guides/streaming-responses).

Completed replies use stop reasons `"stop"`, `"tool_calls"` or `"refusal"`.
An incomplete `max_output_tokens` reply with non-empty text and no function
call returns that text and usage with `"length"` and no error, like Chat
mode. With no text or any function call, it returns an error instead.
Other incomplete reasons (including `content_filter`) and failed replies
also return errors, retaining partial text and usage but never tool calls.
Incomplete replies never retain `ProviderData`, so later turns use plain
text. Chat mode keeps its existing partial-text/`"length"` behavior.

## Choosing between providers, or using both
Every connector has the same constructor shape, so the choice is one
line and the harness code is identical either way:
```
// either
model, e := anthropic.New("", "claude-sonnet-4-5")
// or
model, e := openai.New("", "gpt-5.4-mini")

harness, e := agent.New(model, agent.WithTools(...))
```
Using both is just two harnesses in one program — for example an
Anthropic lead agent with an OpenAI subagent plugged in as a tool:
```
child, e := agent.New(openaiModel,
        agent.WithSystemPrompt("You are a research subagent."))
lead, e := agent.New(anthropicModel,
        agent.WithTools(agent.AsTool("openai_research",
                "Ask the OpenAI subagent to research a question", child)))
```
See `../example/providers` for a runnable version
(`-provider anthropic|openai|both`).
