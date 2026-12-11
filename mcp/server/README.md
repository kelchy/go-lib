# MCP Server Wrapper
- https://modelcontextprotocol.io
- https://github.com/modelcontextprotocol/go-sdk

Wraps the official Model Context Protocol Go SDK with the same shape as the
http/server module: construct with `New`, register tools, prompts and
resources, then serve over stdio, mount `Handler()` on an existing router,
or `RunHTTP` standalone with graceful shutdown.

Logging uses uppercase `MCP_SERVER_*` scopes through the log module. The
default logger is `erroronly`: for a stdio server stdout is the protocol
channel, and a stray log line corrupts it.

## Usage
```
      import (
              "github.com/kelchy/go-lib/mcp/server"
      )
```
- Initialize and register a typed tool (input schema inferred from the struct)
```
srv, e := server.New("my-server", "v1.0.0", server.WithInstructions("be helpful"))

type greetIn struct {
        Name string `json:"name" jsonschema:"who to greet"`
}
type greetOut struct {
        Greeting string `json:"greeting"`
}
server.AddTool(srv, &server.Tool{Name: "greet", Description: "greet someone"},
        func(ctx context.Context, req *server.CallToolRequest, in greetIn) (*server.CallToolResult, greetOut, error) {
                return nil, greetOut{Greeting: "hello " + in.Name}, nil
        })
```
- Prompts and resources
```
srv.AddPrompt(&server.Prompt{Name: "greet-prompt"}, promptHandler)
srv.AddResource(&server.Resource{URI: "doc://guide", MIMEType: "text/plain"}, resourceHandler)
srv.AddResourceTemplate(&server.ResourceTemplate{URITemplate: "doc://{name}"}, resourceHandler)
```
- Serve over stdio (local subprocess, e.g. launched by an MCP host)
```
e := srv.RunStdio(ctx)
```
- Serve Streamable HTTP standalone (stateless by default, graceful SIGTERM
  shutdown), or mount the handler on the http/server router
```
e := srv.RunHTTP("127.0.0.1:8080")
rtr.Engine.Handle("/mcp", srv.Handler())
```
- Auth and other HTTP concerns go through middleware
```
srv, e := server.New("my-server", "v1.0.0", server.WithMiddleware(authMiddleware))
```
- Anything not wrapped is reachable through the underlying SDK server:
  `srv.Server`.
