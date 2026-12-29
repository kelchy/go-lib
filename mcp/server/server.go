// Package server provides an MCP server with the same shape as the http
// server module: construct with New, register tools, prompts and resources,
// then RunStdio, mount Handler on an existing router, or RunHTTP standalone.
//
// It wraps the official Model Context Protocol Go SDK
// (github.com/modelcontextprotocol/go-sdk); the underlying SDK server is
// exposed as Server.Server for anything this package does not wrap.
//
// Logging follows the other modules (uppercase MCP_SERVER_* scopes through
// github.com/kelchy/go-lib/log), with one difference: the default logger is
// "erroronly", because for a stdio server stdout is the protocol channel and
// a stray log line corrupts it.
package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kelchy/go-lib/log"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Type aliases so callers rarely need to import the SDK directly.
type (
	Tool                = sdk.Tool
	Prompt              = sdk.Prompt
	PromptArgument      = sdk.PromptArgument
	Resource            = sdk.Resource
	ResourceTemplate    = sdk.ResourceTemplate
	CallToolRequest     = sdk.CallToolRequest
	CallToolResult      = sdk.CallToolResult
	GetPromptRequest    = sdk.GetPromptRequest
	GetPromptResult     = sdk.GetPromptResult
	PromptMessage       = sdk.PromptMessage
	ReadResourceRequest = sdk.ReadResourceRequest
	ReadResourceResult  = sdk.ReadResourceResult
	ResourceContents    = sdk.ResourceContents
	TextContent         = sdk.TextContent
	PromptHandler       = sdk.PromptHandler
	ResourceHandler     = sdk.ResourceHandler
	Transport           = sdk.Transport
	ServerOptions       = sdk.ServerOptions
)

// DefaultShutdownTimeout - how long RunHTTP waits for in-flight requests
const DefaultShutdownTimeout = 10 * time.Second

// Server - initialized instance
type Server struct {
	Server *sdk.Server

	log             log.Log
	stateless       bool
	jsonResponse    bool
	middleware      []func(http.Handler) http.Handler
	shutdownTimeout time.Duration
}

type config struct {
	instructions    string
	stateless       bool
	jsonResponse    bool
	middleware      []func(http.Handler) http.Handler
	shutdownTimeout time.Duration
	logType         string
	sdkOptions      *sdk.ServerOptions
}

// Option configures a Server at construction.
type Option func(*config)

// WithInstructions sets instructions sent to connected clients.
func WithInstructions(instructions string) Option {
	return func(c *config) { c.instructions = instructions }
}

// WithStateless controls Streamable HTTP stateless mode (default true, as
// current protocol revisions require). Set false for session-based clients.
func WithStateless(stateless bool) Option {
	return func(c *config) { c.stateless = stateless }
}

// WithJSONResponse makes Streamable HTTP return plain JSON instead of an
// event stream.
func WithJSONResponse(jsonResponse bool) Option {
	return func(c *config) { c.jsonResponse = jsonResponse }
}

// WithMiddleware wraps the HTTP handler, outermost first. Use it for auth.
func WithMiddleware(middleware ...func(http.Handler) http.Handler) Option {
	return func(c *config) { c.middleware = append(c.middleware, middleware...) }
}

// WithShutdownTimeout sets how long RunHTTP waits for in-flight requests.
func WithShutdownTimeout(timeout time.Duration) Option {
	return func(c *config) { c.shutdownTimeout = timeout }
}

// WithLogger changes the logger mode. The default is "erroronly" so stdio
// transport is never corrupted by stdout log lines.
func WithLogger(logType string) Option {
	return func(c *config) { c.logType = logType }
}

// WithServerOptions passes options through to the SDK server.
func WithServerOptions(options *sdk.ServerOptions) Option {
	return func(c *config) { c.sdkOptions = options }
}

// New - constructor function to initialize an instance
func New(name, version string, opts ...Option) (*Server, error) {
	cfg := config{stateless: true, shutdownTimeout: DefaultShutdownTimeout, logType: "erroronly"}
	for _, opt := range opts {
		opt(&cfg)
	}
	l, err := log.New(cfg.logType)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) == "" || strings.TrimSpace(version) == "" {
		err = errors.New("mcp server name and version must not be empty")
		l.Error("MCP_SERVER_NEW", err)
		return nil, err
	}
	if cfg.shutdownTimeout < 0 {
		err = errors.New("mcp server shutdown timeout must not be negative")
		l.Error("MCP_SERVER_NEW", err)
		return nil, err
	}
	sdkOptions := cfg.sdkOptions
	if sdkOptions == nil {
		sdkOptions = &sdk.ServerOptions{}
	}
	if cfg.instructions != "" {
		sdkOptions.Instructions = cfg.instructions
	}
	return &Server{
		Server:          sdk.NewServer(&sdk.Implementation{Name: name, Version: version}, sdkOptions),
		log:             l,
		stateless:       cfg.stateless,
		jsonResponse:    cfg.jsonResponse,
		middleware:      cfg.middleware,
		shutdownTimeout: cfg.shutdownTimeout,
	}, nil
}

// AddTool registers a typed tool handler. It is a package function because
// Go methods cannot have type parameters. The input schema is inferred from
// In; the handler returns a result, a typed output and an error.
func AddTool[In, Out any](srv *Server, tool *Tool, handler sdk.ToolHandlerFor[In, Out]) {
	sdk.AddTool(srv.Server, tool, handler)
}

// AddPrompt registers a prompt handler.
func (srv *Server) AddPrompt(prompt *Prompt, handler PromptHandler) {
	srv.Server.AddPrompt(prompt, handler)
}

// AddResource registers a resource handler.
func (srv *Server) AddResource(resource *Resource, handler ResourceHandler) {
	srv.Server.AddResource(resource, handler)
}

// AddResourceTemplate registers a resource template handler.
func (srv *Server) AddResourceTemplate(template *ResourceTemplate, handler ResourceHandler) {
	srv.Server.AddResourceTemplate(template, handler)
}

// Handler returns the Streamable HTTP handler, wrapped in any middleware
// from WithMiddleware, for mounting on an existing router (for example the
// http/server module's Engine at "/mcp").
func (srv *Server) Handler() http.Handler {
	handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server {
		return srv.Server
	}, &sdk.StreamableHTTPOptions{
		Stateless:    srv.stateless,
		JSONResponse: srv.jsonResponse,
	})
	var wrapped http.Handler = handler
	for i := len(srv.middleware) - 1; i >= 0; i-- {
		wrapped = srv.middleware[i](wrapped)
	}
	return wrapped
}

// RunStdio serves over stdin/stdout until ctx is done or the client
// disconnects. ctx can be nil.
func (srv *Server) RunStdio(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return srv.runTransport(ctx, &sdk.StdioTransport{})
}

func (srv *Server) runTransport(ctx context.Context, transport Transport) error {
	err := srv.Server.Run(ctx, transport)
	if err != nil && !errors.Is(err, context.Canceled) {
		srv.log.Error("MCP_SERVER_STDIO", err)
		return err
	}
	return nil
}

// Connect connects the server to a transport, for example one half of
// sdk.NewInMemoryTransports in tests. ctx can be nil.
func (srv *Server) Connect(ctx context.Context, transport Transport) (*sdk.ServerSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	session, err := srv.Server.Connect(ctx, transport, nil)
	if err != nil {
		srv.log.Error("MCP_SERVER_CONNECT", err)
	}
	return session, err
}

// RunHTTP serves Streamable HTTP on addr until SIGINT or SIGTERM, then shuts
// down gracefully. Returns nil after a graceful shutdown.
func (srv *Server) RunHTTP(addr string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return srv.RunHTTPContext(ctx, addr)
}

// RunHTTPContext serves Streamable HTTP on addr until ctx is done, then
// shuts down gracefully. Returns nil after a graceful shutdown. ctx can be
// nil, in which case it serves until the listener fails.
func (srv *Server) RunHTTPContext(ctx context.Context, addr string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(addr) == "" {
		addr = "127.0.0.1:8080"
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		srv.log.Error("MCP_SERVER_HTTP", err)
		return err
	}
	return srv.serveHTTP(ctx, listener)
}

func (srv *Server) serveHTTP(ctx context.Context, listener net.Listener) error {
	httpServer := &http.Server{Handler: srv.Handler()}
	errCh := make(chan error, 1)
	go func() { errCh <- httpServer.Serve(listener) }()
	select {
	case err := <-errCh:
		srv.log.Error("MCP_SERVER_HTTP", err)
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), srv.shutdownTimeout)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			srv.log.Error("MCP_SERVER_HTTP_SHUTDOWN", err)
			return err
		}
		<-errCh //nolint:errcheck // ErrServerClosed after graceful shutdown
		return nil
	}
}
