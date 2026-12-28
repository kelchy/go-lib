# OpenAI Connector
OpenAI provider connector for the agent harness. It implements
`agent.Model` over the OpenAI Chat Completions API, including tool
calls and streaming text deltas. Chat Completions is used rather than
the Responses API because its message list maps one-to-one onto the
harness conversation (system / user / assistant `tool_calls` / tool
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
  `max_completion_tokens`), `WithTemperature`,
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
