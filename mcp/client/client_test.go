package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type greetIn struct {
	Name string `json:"name"`
}

type greetOut struct {
	Greeting string `json:"greeting"`
}

// sdkServer builds an SDK server with two of everything so pagination with
// PageSize 1 is exercised.
func sdkServer() *sdk.Server {
	srv := sdk.NewServer(&sdk.Implementation{Name: "test-server", Version: "v0.1.0"},
		&sdk.ServerOptions{PageSize: 1})
	sdk.AddTool(srv, &sdk.Tool{Name: "greet"},
		func(_ context.Context, _ *sdk.CallToolRequest, in greetIn) (*sdk.CallToolResult, greetOut, error) {
			return nil, greetOut{Greeting: "hello " + in.Name}, nil
		})
	sdk.AddTool(srv, &sdk.Tool{Name: "fail"},
		func(_ context.Context, _ *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, struct{}, error) {
			return &sdk.CallToolResult{
				IsError: true,
				Content: []sdk.Content{&sdk.TextContent{Text: "it broke"}},
			}, struct{}{}, nil
		})
	srv.AddTool(&sdk.Tool{Name: "text-json", InputSchema: map[string]interface{}{"type": "object"}},
		func(_ context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{
				Content: []sdk.Content{&sdk.TextContent{Text: `{"greeting":"from text"}`}},
			}, nil
		})
	for _, name := range []string{"prompt-a", "prompt-b"} {
		srv.AddPrompt(&sdk.Prompt{Name: name},
			func(_ context.Context, _ *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
				return &sdk.GetPromptResult{Messages: []*sdk.PromptMessage{
					{Role: "user", Content: &sdk.TextContent{Text: "say hi"}},
				}}, nil
			})
	}
	for _, uri := range []string{"doc://a", "doc://b"} {
		uri := uri
		srv.AddResource(&sdk.Resource{URI: uri, MIMEType: "text/plain"},
			func(_ context.Context, _ *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
				return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{
					{URI: uri, MIMEType: "text/plain", Text: "content " + uri},
				}}, nil
			})
	}
	for _, tmpl := range []string{"doc://{a}", "doc://{b}"} {
		srv.AddResourceTemplate(&sdk.ResourceTemplate{URITemplate: tmpl},
			func(_ context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
				return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{
					{URI: req.Params.URI, MIMEType: "text/plain", Text: "templated"},
				}}, nil
			})
	}
	return srv
}

func connectInMemory(t *testing.T, opts ...Option) *Session {
	t.Helper()
	srv := sdkServer()
	serverTransport, clientTransport := sdk.NewInMemoryTransports()
	serverSession, err := srv.Connect(context.Background(), serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	c, err := New("test-client", "v0.1.0", opts...)
	if err != nil {
		t.Fatal(err)
	}
	session, err := c.Connect(nil, clientTransport) //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestNewValidationAndOptions(t *testing.T) {
	if _, err := New("", "v1"); err == nil {
		t.Fatal("empty name expected error")
	}
	if _, err := New("name", ""); err == nil {
		t.Fatal("empty version expected error")
	}
	if _, err := New("name", "v1", WithLogger("bogus")); err == nil {
		t.Fatal("invalid logger expected error")
	}
	c, err := New("name", "v1",
		WithHeaders(map[string]string{"X-Test": "1"}),
		WithBearerToken("secret"),
		WithHTTPClient(&http.Client{Timeout: time.Second}),
		WithCommandEnv([]string{"A=B"}),
		WithCommandDir(t.TempDir()),
		WithLogger("standard"),
		WithClientOptions(&sdk.ClientOptions{}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if c.Client == nil || c.headers["Authorization"] != "Bearer secret" || c.headers["X-Test"] != "1" {
		t.Fatalf("client options not applied: %#v", c)
	}
}

func TestSessionMethods(t *testing.T) {
	session := connectInMemory(t)
	ctx := context.Background()
	tools, err := session.ListTools(nil) //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil || len(tools) != 3 {
		t.Fatalf("ListTools = (%d, %v)", len(tools), err)
	}
	var out greetOut
	if err := session.CallToolInto(ctx, "greet", greetIn{Name: "Ada"}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Greeting != "hello Ada" {
		t.Fatalf("CallToolInto = %+v", out)
	}
	if err := session.CallToolInto(ctx, "text-json", nil, &out); err != nil {
		t.Fatal(err)
	}
	if out.Greeting != "from text" {
		t.Fatalf("CallToolInto text = %+v", out)
	}
	if err := session.CallToolInto(ctx, "fail", nil, &out); err == nil {
		t.Fatal("tool error result expected error")
	}
	if err := session.CallToolInto(ctx, "greet", greetIn{Name: "Ada"}, nil); err == nil {
		t.Fatal("nil out expected error")
	}
	var wrong struct {
		Greeting int `json:"greeting"`
	}
	if err := session.CallToolInto(ctx, "greet", greetIn{Name: "Ada"}, &wrong); err == nil {
		t.Fatal("mismatched out expected error")
	}
	if err := session.CallToolInto(ctx, "text-json", nil, &wrong); err == nil {
		t.Fatal("mismatched text out expected error")
	}
	if _, err := session.CallTool(nil, "missing-tool", nil); err == nil { //nolint:staticcheck // nil ctx is part of the API contract
		t.Fatal("missing tool expected error")
	}
	if err := session.CallToolInto(ctx, "missing-tool", nil, &out); err == nil {
		t.Fatal("missing tool Into expected error")
	}

	prompts, err := session.ListPrompts(nil) //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil || len(prompts) != 2 {
		t.Fatalf("ListPrompts = (%d, %v)", len(prompts), err)
	}
	prompt, err := session.GetPrompt(nil, "prompt-a", nil) //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil || len(prompt.Messages) != 1 {
		t.Fatalf("GetPrompt = (%#v, %v)", prompt, err)
	}
	if _, err := session.GetPrompt(ctx, "missing", nil); err == nil {
		t.Fatal("missing prompt expected error")
	}

	resources, err := session.ListResources(nil) //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil || len(resources) != 2 {
		t.Fatalf("ListResources = (%d, %v)", len(resources), err)
	}
	templates, err := session.ListResourceTemplates(nil) //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil || len(templates) != 2 {
		t.Fatalf("ListResourceTemplates = (%d, %v)", len(templates), err)
	}
	resource, err := session.ReadResource(nil, "doc://a") //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil || resource.Contents[0].Text != "content doc://a" {
		t.Fatalf("ReadResource = (%#v, %v)", resource, err)
	}
	if _, err := session.ReadResource(ctx, "doc://missing/deep"); err == nil {
		t.Fatal("missing resource expected error")
	}
}

func TestSessionErrorsAfterClose(t *testing.T) {
	session := connectInMemory(t)
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := session.ListTools(ctx); err == nil {
		t.Fatal("ListTools after close expected error")
	}
	if _, err := session.ListPrompts(ctx); err == nil {
		t.Fatal("ListPrompts after close expected error")
	}
	if _, err := session.ListResources(ctx); err == nil {
		t.Fatal("ListResources after close expected error")
	}
	if _, err := session.ListResourceTemplates(ctx); err == nil {
		t.Fatal("ListResourceTemplates after close expected error")
	}
}

func TestConnectHTTP(t *testing.T) {
	srv := sdkServer()
	handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv },
		&sdk.StreamableHTTPOptions{Stateless: true})
	var sawAuth string
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		handler.ServeHTTP(w, r)
	}))
	defer httpServer.Close()

	c, err := New("test-client", "v0.1.0",
		WithBearerToken("secret"),
		WithHTTPClient(&http.Client{Timeout: 10 * time.Second, Transport: http.DefaultTransport}),
	)
	if err != nil {
		t.Fatal(err)
	}
	session, err := c.ConnectHTTP(context.Background(), httpServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	var out greetOut
	if err := session.CallToolInto(context.Background(), "greet", greetIn{Name: "Grace"}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Greeting != "hello Grace" || sawAuth != "Bearer secret" {
		t.Fatalf("HTTP call = (%+v, auth %q)", out, sawAuth)
	}

	for _, rawURL := range []string{"", "ftp://example.com", "https://", "://bad"} {
		if _, err := c.ConnectHTTP(context.Background(), rawURL); err == nil {
			t.Fatalf("ConnectHTTP(%q) expected error", rawURL)
		}
	}
	if _, err := c.ConnectHTTP(context.Background(), "http://127.0.0.1:1/mcp"); err == nil {
		t.Fatal("unreachable server expected error")
	}
}

// TestHelperProcess is the stdio MCP server subprocess for
// TestConnectCommand; it only runs when re-executed with the env flag.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("MCP_CLIENT_TEST_HELPER") != "1" {
		return
	}
	srv := sdkServer()
	_ = srv.Run(context.Background(), &sdk.StdioTransport{})
	os.Exit(0)
}

func TestConnectCommand(t *testing.T) {
	c, err := New("test-client", "v0.1.0",
		WithCommandEnv([]string{"MCP_CLIENT_TEST_HELPER=1"}),
		WithCommandDir(t.TempDir()),
	)
	if err != nil {
		t.Fatal(err)
	}
	session, err := c.ConnectCommand(context.Background(), os.Args[0],
		"-test.run=TestHelperProcess", "-test.v=false")
	if err != nil {
		t.Fatal(err)
	}
	var out greetOut
	if err := session.CallToolInto(context.Background(), "greet", greetIn{Name: "Lin"}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Greeting != "hello Lin" {
		t.Fatalf("command call = %+v", out)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := c.ConnectCommand(context.Background(), ""); err == nil {
		t.Fatal("empty command expected error")
	}
	if _, err := c.ConnectCommand(context.Background(), "definitely-not-a-real-command-xyz"); err == nil {
		t.Fatal("missing command expected error")
	}
}

func TestHeaderTransport(t *testing.T) {
	transport := &headerTransport{
		base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("X-Test") != "1" {
				return nil, fmt.Errorf("header missing")
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}, nil
		}),
		headers: map[string]string{"X-Test": "1"},
	}
	req := httptest.NewRequest(http.MethodGet, "http://example.com", nil)
	resp, err := transport.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("RoundTrip = (%v, %v)", resp, err)
	}
	if req.Header.Get("X-Test") != "" {
		t.Fatal("original request must not be mutated")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }
