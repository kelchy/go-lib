# Grok Connector
Grok provider connector for the agent harness. It implements
`agent.Model` over xAI's Chat Completions API (`https://api.x.ai/v1`), including tool
calls and streaming text deltas. Chat Completions is used rather than
the Responses API because its message list maps one-to-one onto the
harness conversation (system / user / assistant `tool_calls` / tool
results) and its streaming chunks carry text deltas plus a final usage
chunk, matching `Complete` and `CompleteStream` without server-side
conversation state.

Provider connectors are packages inside the agent module with the same
shape — `New(apiKey, model, opts...)` returning an `agent.Model` —
opt-in by import like `agent/anthropic`, `agent/openai` and `agent/mcp`, so choosing a
provider is a constructor change, not a harness change. This is a
library, not a server: it owns no transport, session or call state.
Text only — Grok realtime voice is a separate, later addition.

xAI's API is OpenAI-compatible, so the connector reuses the official
OpenAI Go SDK already required by `agent/openai`, pointed at xAI — no
new dependency enters the agent module graph.

Logging uses uppercase `AGENT_GROK_*` scopes through the log module.

## Usage
```
      import (
              "github.com/kelchy/go-lib/agent"
              "github.com/kelchy/go-lib/agent/grok"
      )
```
- Construct the connector (empty key falls back to `XAI_API_KEY`)
  and plug it into the harness
```
model, e := grok.New("", "grok-4.7")
harness, e := agent.New(model,
        agent.WithSystemPrompt("You are a support agent."),
        agent.WithTools(...),
        agent.WithObserver(obs),
        agent.WithModelProvider("grok"),
        agent.WithModelName(model.Model()),
)
result, e := harness.RunSession(ctx, sessionID, input)
```
- Options: `WithMaxTokens` (default 4096, sent as
  `max_completion_tokens`), `WithTemperature`, `WithBaseURL`
  (default `https://api.x.ai/v1`; proxies/gateways), `WithHTTPClient`, `WithLogger`.
- `CompleteStream(ctx, req, onDelta)` delivers text deltas as they
  arrive for transports that speak incrementally (voice), and still
  returns the full `agent.Response` with usage.
- Tool results: Chat Completions tool messages have no `is_error`
  flag, so a failed tool's error text is sent as the tool content.

## Choosing between providers, or using several
Every connector has the same constructor shape, so the choice is one
line and the harness code is identical either way:
```
// either
model, e := anthropic.New("", "claude-sonnet-4-5")
// or
model, e := grok.New("", "grok-4.7")

harness, e := agent.New(model, agent.WithTools(...))
```
Using several is just several harnesses in one program — for example an
Anthropic lead agent with a Grok subagent plugged in as a tool:
```
child, e := agent.New(grokModel,
        agent.WithSystemPrompt("You are a research subagent."))
lead, e := agent.New(anthropicModel,
        agent.WithTools(agent.AsTool("grok_research",
                "Ask the Grok subagent to research a question", child)))
```
See `../example/providers` for a runnable version
(`-providers anthropic,openai,grok` — any subset, first leads).
