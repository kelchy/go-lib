# MCP Client Wrapper
- https://modelcontextprotocol.io
- https://github.com/modelcontextprotocol/go-sdk

Wraps the official Model Context Protocol Go SDK with the same shape as the
http/client module: construct with `New`, connect to a server over
Streamable HTTP or a stdio subprocess, then call tools, read resources and
get prompts through the session. Logging uses uppercase `MCP_CLIENT_*`
scopes through the log module.

## Usage
```
      import (
              "github.com/kelchy/go-lib/mcp/client"
      )
```
- Initialize and connect to a Streamable HTTP server
```
c, e := client.New("my-client", "v1.0.0", client.WithBearerToken(token))
session, e := c.ConnectHTTP(ctx, "https://example.com/mcp")
defer session.Close()
```
- Or launch a stdio server subprocess
```
session, e := c.ConnectCommand(ctx, "my-mcp-server", "--flag")
```
- List and call tools, typed with CallToolInto
```
tools, e := session.ListTools(ctx)
var out struct {
        Greeting string `json:"greeting"`
}
e = session.CallToolInto(ctx, "greet", map[string]interface{}{"name": "Ada"}, &out)
```
- Prompts and resources (lists follow pagination)
```
prompts, e := session.ListPrompts(ctx)
prompt, e := session.GetPrompt(ctx, "greet-prompt", map[string]string{"name": "Ada"})
resources, e := session.ListResources(ctx)
resource, e := session.ReadResource(ctx, "doc://guide")
```
- Anything not wrapped is reachable through the underlying SDK client and
  session: `c.Client`, `session.Session`.
