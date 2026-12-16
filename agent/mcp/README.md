# Agent MCP Bridge
Adapts the tools an MCP server exposes into `agent.Tool` values, so a
harness can call them like any local tool. It is part of the `agent`
module, not a separate module: import it only in projects that want MCP
tools, and the MCP client and SDK stay out of the build otherwise.

Logging uses uppercase `AGENT_MCP_*` scopes through the log module.

## Usage
```
      import (
              "github.com/kelchy/go-lib/agent"
              agentmcp "github.com/kelchy/go-lib/agent/mcp"
              "github.com/kelchy/go-lib/mcp/client"
      )
```
- Connect a session with the mcp/client module, then initialise a harness
  with its tools in one call
```
c, e := client.New("my-client", "v1.0.0", client.WithBearerToken(token))
session, e := c.ConnectHTTP(ctx, "https://example.com/mcp")
defer session.Close()

harness, e := agentmcp.New(ctx, model, session,
        agentmcp.WithAgentOptions(
                agent.WithInstructionsFile("AGENTS.md"),
                agent.WithMaxSteps(25),
        ),
)
result, e := harness.Run(ctx, "summarise today's alerts")
```
- Or adapt the tools yourself and compose them with local tools and tools
  from other MCP servers. `Tools` snapshots the server's tool list at call
  time; call it again to pick up tools added later
```
mcpTools, e := agentmcp.Tools(ctx, session, agentmcp.WithPrefix("github_"))
harness, e := agent.New(model, agent.WithTools(append(mcpTools, localTools...)...))
```
- `WithPrefix` namespaces tool names when several servers share one
  harness; the server is still called by the original name. `WithTools`
  merges local tools into `New` alongside the MCP tools.
- Tool arguments are forwarded as decoded JSON. Text content is returned
  to the model, structured content as JSON when there is no text, and
  non-text content (image, audio, resource) is marked rather than inlined.
  A tool error result is fed back to the model like any tool failure.
