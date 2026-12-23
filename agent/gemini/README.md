# Gemini Connector
Gemini provider connector for the agent harness. It implements
`agent.Model` over the Gemini generateContent API, including tool
calls and streaming text deltas. This is the text connector; Gemini
Live (speech-to-speech) is a voice transport, not a Model, and belongs
with the voice layer when it is built.

Provider connectors are packages inside the agent module with the same
shape — `New(apiKey, model, opts...)` returning an `agent.Model` —
opt-in by import like `agent/anthropic`, `agent/openai` and
`agent/mcp`, so choosing a provider is a constructor change, not a
harness change. This is a library, not a server: it owns no transport,
session or call state.

Logging uses uppercase `AGENT_GEMINI_*` scopes through the log module.

## Usage
```
      import (
              "github.com/kelchy/go-lib/agent"
              "github.com/kelchy/go-lib/agent/gemini"
      )
```
- Construct the connector (empty key falls back to `GEMINI_API_KEY`,
  then `GOOGLE_API_KEY`) and plug it into the harness
```
model, e := gemini.New("", "gemini-3.5-flash-lite")
harness, e := agent.New(model,
        agent.WithSystemPrompt("You are a support agent."),
        agent.WithTools(...),
        agent.WithObserver(obs),
        agent.WithModelProvider("gemini"),
        agent.WithModelName(model.Model()),
)
result, e := harness.RunSession(ctx, sessionID, input)
```
- Options: `WithMaxTokens` (default 4096, sent as `maxOutputTokens`),
  `WithTemperature`, `WithBaseURL` (proxies/gateways), `WithHTTPClient`,
  `WithLogger`.
- `CompleteStream(ctx, req, onDelta)` delivers text deltas as they
  arrive for transports that speak incrementally (voice), and still
  returns the full `agent.Response` with usage.
- Tool results: Gemini function responses carry an explicit channel —
  a successful tool sends `{"output": ...}`, a failed one
  `{"error": ...}` — matched to the call by id and name. Thought parts
  in a reply are not surfaced as message text.

## Choosing between providers, or using several
Every connector has the same constructor shape, so the choice is one
line and the harness code is identical either way:
```
// either
model, e := anthropic.New("", "claude-sonnet-4-5")
// or
model, e := openai.New("", "gpt-5.4-mini")
// or
model, e := gemini.New("", "gemini-3.5-flash-lite")

harness, e := agent.New(model, agent.WithTools(...))
```
Using several is just several harnesses in one program — for example
an Anthropic lead agent with an OpenAI or Gemini subagent plugged in
as a tool:
```
child, e := agent.New(geminiModel,
        agent.WithSystemPrompt("You are a research subagent."))
lead, e := agent.New(anthropicModel,
        agent.WithTools(agent.AsTool("gemini_research",
                "Ask the Gemini subagent to research a question", child)))
```
See `../example/providers` for a runnable version
(`-providers anthropic,openai,gemini` — any subset, first leads).
