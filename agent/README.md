# Agent Harness
Standard agentic run loop for go-lib projects: drive a model, dispatch its
tool calls, feed results back, repeat until the model answers or a limit is
hit.

The core depends only on interfaces, so it is replicable across projects:
model providers, tool sources (for example MCP servers via the mcp/client
module) and memory stores are adapters; projects differ in prompt, tools
and policy, never in loop mechanics, logging or safety plumbing.

Logging uses uppercase `AGENT_*` scopes through the log module, one line
per step with token usage.

## Usage
```
      import (
              "github.com/kelchy/go-lib/agent"
      )
```
- Initialize with a model adapter, instructions and tools
```
harness, e := agent.New(model,
        agent.WithInstructionsFile("AGENTS.md"),
        agent.WithTools(tools...),
        agent.WithMaxSteps(25),
        agent.WithToolTimeout(30*time.Second),
        agent.WithMemory(agent.NewInMemoryMemory()),
)
result, e := harness.Run(ctx, "summarise today's alerts")
// result.Text, result.Steps, result.Usage, result.ToolCalls
```
- Sessions keep history through the Memory interface
```
result, e := harness.RunSession(ctx, sessionID, input)
```
- Policy: approve or deny tool calls before they run; a denial is fed back
  to the model, and tool errors likewise never kill the run
```
agent.WithApproval(func(ctx context.Context, call agent.ToolCall) (bool, error) {
        return call.Name != "delete_everything", nil
})
```
- Hooks observe model and tool calls; a compactor shrinks history when the
  context window fills
```
agent.WithHooks(agent.Hooks{OnToolStart: logToolCall})
agent.WithCompactor(100, summariseOlderTurns)
```
- Structured output and subagents
```
e := harness.RunInto(ctx, input, &out)
researchTool := agent.AsTool("research", "research a topic", childHarness)
```
- A tool is any implementation of `agent.Tool`; `agent.FuncTool` adapts a
  function. A model is any implementation of `agent.Model`; provider
  adapters live in sibling modules.
- MCP tools: the `agent/mcp` package, part of this module, adapts an
  mcp/client session's tools into `agent.Tool` values and can initialise a
  harness with them in one call. Import it only in projects that want MCP
  tools; see `mcp/README.md`.
