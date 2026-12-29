package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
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

func testServer(t *testing.T, opts ...Option) *Server {
	t.Helper()
	srv, err := New("test-server", "v0.1.0", opts...)
	if err != nil {
		t.Fatal(err)
	}
	AddTool(srv, &Tool{Name: "greet", Description: "greet someone"},
		func(_ context.Context, _ *CallToolRequest, in greetIn) (*CallToolResult, greetOut, error) {
			return nil, greetOut{Greeting: "hello " + in.Name}, nil
		})
	srv.AddPrompt(&Prompt{Name: "greet-prompt"},
		func(_ context.Context, _ *GetPromptRequest) (*GetPromptResult, error) {
			return &GetPromptResult{Messages: []*PromptMessage{
				{Role: "user", Content: &TextContent{Text: "say hi"}},
			}}, nil
		})
	srv.AddResource(&Resource{URI: "doc://guide", MIMEType: "text/plain"},
		func(_ context.Context, _ *ReadResourceRequest) (*ReadResourceResult, error) {
			return &ReadResourceResult{Contents: []*ResourceContents{
				{URI: "doc://guide", MIMEType: "text/plain", Text: "guide"},
			}}, nil
		})
	srv.AddResourceTemplate(&ResourceTemplate{URITemplate: "doc://{name}"},
		func(_ context.Context, req *ReadResourceRequest) (*ReadResourceResult, error) {
			return &ReadResourceResult{Contents: []*ResourceContents{
				{URI: req.Params.URI, MIMEType: "text/plain", Text: "templated"},
			}}, nil
		})
	return srv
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
	if _, err := New("name", "v1", WithShutdownTimeout(-time.Second)); err == nil {
		t.Fatal("negative shutdown timeout expected error")
	}
	srv := testServer(t,
		WithInstructions("be helpful"),
		WithStateless(false),
		WithJSONResponse(true),
		WithShutdownTimeout(time.Second),
		WithLogger("erroronly"),
		WithServerOptions(&sdk.ServerOptions{PageSize: 1}),
	)
	if srv.Server == nil {
		t.Fatal("underlying SDK server not exposed")
	}
}

func TestInMemoryClientServer(t *testing.T) {
	srv := testServer(t)
	serverTransport, clientTransport := sdk.NewInMemoryTransports()
	serverSession, err := srv.Connect(nil, serverTransport) //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = serverSession.Close() }()

	client := sdk.NewClient(&sdk.Implementation{Name: "test-client", Version: "v0.1.0"}, nil)
	session, err := client.Connect(context.Background(), clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	result, err := session.CallTool(context.Background(), &sdk.CallToolParams{
		Name: "greet", Arguments: map[string]interface{}{"name": "Ada"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError || len(result.Content) == 0 {
		t.Fatalf("call tool result = %#v", result)
	}
	prompt, err := session.GetPrompt(context.Background(), &sdk.GetPromptParams{Name: "greet-prompt"})
	if err != nil || len(prompt.Messages) != 1 {
		t.Fatalf("get prompt = (%#v, %v)", prompt, err)
	}
	resource, err := session.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: "doc://guide"})
	if err != nil || resource.Contents[0].Text != "guide" {
		t.Fatalf("read resource = (%#v, %v)", resource, err)
	}
	templated, err := session.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: "doc://other"})
	if err != nil || templated.Contents[0].Text != "templated" {
		t.Fatalf("read templated resource = (%#v, %v)", templated, err)
	}
}

func TestHandlerMiddlewareAndHTTP(t *testing.T) {
	var order []string
	middleware := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				if r.Header.Get("Authorization") != "Bearer secret" {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r)
			})
		}
	}
	srv := testServer(t, WithMiddleware(middleware("outer"), middleware("inner")))
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	// Unauthorised request is rejected by middleware.
	resp, err := http.Post(httpServer.URL, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorised status = %d", resp.StatusCode)
	}

	// Authorised SDK client can call the tool over Streamable HTTP.
	transport := &sdk.StreamableClientTransport{
		Endpoint: httpServer.URL,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.Header.Set("Authorization", "Bearer secret")
			return http.DefaultTransport.RoundTrip(clone)
		})},
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "test-client", Version: "v0.1.0"}, nil)
	session, err := client.Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	result, err := session.CallTool(context.Background(), &sdk.CallToolParams{
		Name: "greet", Arguments: map[string]interface{}{"name": "Grace"},
	})
	if err != nil || result.IsError {
		t.Fatalf("HTTP call tool = (%#v, %v)", result, err)
	}
	// First request stops at outer (401); authorised requests pass outer then inner.
	if len(order) < 3 || order[0] != "outer" || order[1] != "outer" || order[2] != "inner" {
		t.Fatalf("middleware order = %v", order)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestRunHTTP(t *testing.T) {
	srv := testServer(t)
	if err := srv.RunHTTP("256.256.256.256:99999"); err == nil {
		t.Fatal("invalid address expected error")
	}
	if err := srv.RunHTTPContext(context.Background(), "256.256.256.256:99999"); err == nil {
		t.Fatal("invalid address expected error")
	}

	// Serve on an ephemeral port and shut down via context.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.serveHTTP(ctx, listener) }()
	resp, err := http.Get("http://" + listener.Addr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serveHTTP shutdown error = %v", err)
	}

	// Empty address defaults, cancelled context shuts down.
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	if err := srv.RunHTTPContext(ctx, ""); err != nil {
		t.Fatalf("RunHTTPContext default addr error = %v", err)
	}
	// Nil context with a bad address still errors on listen.
	if err := srv.RunHTTPContext(nil, "256.256.256.256:99999"); err == nil { //nolint:staticcheck // nil ctx is part of the API contract
		t.Fatal("invalid address expected error")
	}

	// A closed listener surfaces a serve error.
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	if err := srv.serveHTTP(context.Background(), closed); err == nil {
		t.Fatal("closed listener expected serve error")
	}
}

func TestRunStdioCancelled(t *testing.T) {
	srv := testServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := srv.RunStdio(ctx); err != nil {
		t.Fatalf("RunStdio cancelled error = %v", err)
	}
}

type failingTransport struct{}

func (failingTransport) Connect(context.Context) (sdk.Connection, error) {
	return nil, errTransport
}

var errTransport = &transportError{}

type transportError struct{}

func (*transportError) Error() string { return "transport failed" }

func TestTransportErrors(t *testing.T) {
	srv := testServer(t)
	if err := srv.runTransport(context.Background(), failingTransport{}); err == nil {
		t.Fatal("runTransport with failing transport expected error")
	}
	if _, err := srv.Connect(context.Background(), failingTransport{}); err == nil {
		t.Fatal("Connect with failing transport expected error")
	}
	if err := srv.RunStdio(nil); err != nil { //nolint:staticcheck // nil ctx is part of the API contract
		// stdin is at EOF in tests; a clean return is expected, but tolerate
		// an EOF-style error from the SDK rather than hanging.
		t.Logf("RunStdio(nil) returned %v", err)
	}
}

func TestServeHTTPShutdownTimeout(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := testServer(t,
		WithShutdownTimeout(time.Nanosecond),
		WithMiddleware(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				entered <- struct{}{}
				<-release
				next.ServeHTTP(w, r)
			})
		}),
	)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.serveHTTP(ctx, listener) }()
	go func() {
		resp, err := http.Get("http://" + listener.Addr().String() + "/")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-entered
	cancel()
	if err := <-done; err == nil {
		t.Fatal("shutdown with in-flight request and tiny timeout expected error")
	}
	close(release)
}
