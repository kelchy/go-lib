# Anthropic Connector
Anthropic provider connector for the agent harness. It implements
`agent.Model` over the Anthropic Messages API, including tool calls and
streaming text deltas.

Provider connectors are packages inside the agent module with the same
shape — `New(apiKey, model, opts...)` returning an `agent.Model` —
opt-in by import like `agent/mcp`, so swapping providers is a
constructor change, not a harness change. This is a library, not a
server: it owns no transport, session or call state.

Logging uses uppercase `AGENT_ANTHROPIC_*` scopes through the log module.

## Usage
```
      import (
              "github.com/kelchy/go-lib/agent"
              "github.com/kelchy/go-lib/agent/anthropic"
      )
```
- Construct the connector (empty key falls back to `ANTHROPIC_API_KEY`)
  and plug it into the harness
```
model, e := anthropic.New("", "claude-sonnet-4-5")
harness, e := agent.New(model,
        agent.WithSystemPrompt("You are a support agent."),
        agent.WithTools(...),
        agent.WithObserver(obs),
        agent.WithModelProvider("anthropic"),
        agent.WithModelName(model.Model()),
)
result, e := harness.RunSession(ctx, sessionID, input)
```
- Options: `WithMaxTokens` (default 4096), `WithTemperature`,
  `WithBaseURL` (proxies/gateways), `WithHTTPClient`, `WithLogger`.
- `CompleteStream(ctx, req, onDelta)` delivers text deltas as they
  arrive for transports that speak incrementally (voice), and still
  returns the full `agent.Response`.
