// Package client provides an MCP client with the same shape as the http
// client module: construct with New, connect to a server over Streamable
// HTTP or a stdio subprocess, then call tools, read resources and get
// prompts through the session.
//
// It wraps the official Model Context Protocol Go SDK
// (github.com/modelcontextprotocol/go-sdk); the underlying SDK client and
// session are exposed for anything this package does not wrap.
//
// Logging follows the other modules: uppercase MCP_CLIENT_* scopes through
// github.com/kelchy/go-lib/log.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"strings"

	"github.com/kelchy/go-lib/log"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Type aliases so callers rarely need to import the SDK directly.
type (
	Tool               = sdk.Tool
	Prompt             = sdk.Prompt
	Resource           = sdk.Resource
	ResourceTemplate   = sdk.ResourceTemplate
	CallToolResult     = sdk.CallToolResult
	GetPromptResult    = sdk.GetPromptResult
	ReadResourceResult = sdk.ReadResourceResult
	TextContent        = sdk.TextContent
	Transport          = sdk.Transport
	ClientOptions      = sdk.ClientOptions
)

// Client - initiated client instance
type Client struct {
	Client *sdk.Client

	log        log.Log
	headers    map[string]string
	httpClient *http.Client
	commandEnv []string
	commandDir string
	sdkOptions *sdk.ClientOptions
}

type config struct {
	headers    map[string]string
	httpClient *http.Client
	commandEnv []string
	commandDir string
	logType    string
	sdkOptions *sdk.ClientOptions
}

// Option configures a Client at construction.
type Option func(*config)

// WithHeaders sets headers sent on Streamable HTTP requests.
func WithHeaders(headers map[string]string) Option {
	return func(c *config) {
		if c.headers == nil {
			c.headers = map[string]string{}
		}
		for key, value := range headers {
			c.headers[key] = value
		}
	}
}

// WithBearerToken sets an Authorization Bearer header for HTTP requests.
func WithBearerToken(token string) Option {
	return WithHeaders(map[string]string{"Authorization": "Bearer " + token})
}

// WithHTTPClient sets the HTTP client used for Streamable HTTP requests.
func WithHTTPClient(client *http.Client) Option {
	return func(c *config) { c.httpClient = client }
}

// WithCommandEnv sets extra environment (KEY=value) for stdio subprocesses.
func WithCommandEnv(env []string) Option {
	return func(c *config) { c.commandEnv = env }
}

// WithCommandDir sets the working directory for stdio subprocesses.
func WithCommandDir(dir string) Option {
	return func(c *config) { c.commandDir = dir }
}

// WithLogger changes the logger mode.
func WithLogger(logType string) Option {
	return func(c *config) { c.logType = logType }
}

// WithClientOptions passes options through to the SDK client.
func WithClientOptions(options *sdk.ClientOptions) Option {
	return func(c *config) { c.sdkOptions = options }
}

// New - creates and returns an MCP client
func New(name, version string, opts ...Option) (*Client, error) {
	cfg := config{}
	for _, opt := range opts {
		opt(&cfg)
	}
	l, err := log.New(cfg.logType)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) == "" || strings.TrimSpace(version) == "" {
		err = errors.New("mcp client name and version must not be empty")
		l.Error("MCP_CLIENT_NEW", err)
		return nil, err
	}
	return &Client{
		Client:     sdk.NewClient(&sdk.Implementation{Name: name, Version: version}, cfg.sdkOptions),
		log:        l,
		headers:    cfg.headers,
		httpClient: cfg.httpClient,
		commandEnv: cfg.commandEnv,
		commandDir: cfg.commandDir,
		sdkOptions: cfg.sdkOptions,
	}, nil
}

// Connect connects to a transport, for example one half of
// sdk.NewInMemoryTransports in tests. ctx can be nil.
func (c *Client) Connect(ctx context.Context, transport Transport) (*Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	session, err := c.Client.Connect(ctx, transport, nil)
	if err != nil {
		c.log.Error("MCP_CLIENT_CONNECT", err)
		return nil, err
	}
	return &Session{Session: session, log: c.log}, nil
}

// ConnectHTTP connects to a Streamable HTTP MCP server at url. ctx can be nil.
func (c *Client) ConnectHTTP(ctx context.Context, rawURL string) (*Session, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		if err == nil {
			err = errors.New("mcp server URL must be an http or https URL with a host")
		}
		c.log.Error("MCP_CLIENT_CONNECT_HTTP", err)
		return nil, err
	}
	httpClient := c.httpClient
	if len(c.headers) > 0 {
		base := http.DefaultTransport
		if httpClient != nil && httpClient.Transport != nil {
			base = httpClient.Transport
		}
		clone := &http.Client{Transport: &headerTransport{base: base, headers: c.headers}}
		if httpClient != nil {
			clone.Timeout = httpClient.Timeout
			clone.CheckRedirect = httpClient.CheckRedirect
			clone.Jar = httpClient.Jar
		}
		httpClient = clone
	}
	return c.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint:   parsed.String(),
		HTTPClient: httpClient,
	})
}

// ConnectCommand launches command as a stdio MCP server subprocess and
// connects to it. ctx can be nil.
func (c *Client) ConnectCommand(ctx context.Context, command string, args ...string) (*Session, error) {
	if strings.TrimSpace(command) == "" {
		err := errors.New("mcp server command must not be empty")
		c.log.Error("MCP_CLIENT_CONNECT_COMMAND", err)
		return nil, err
	}
	cmd := exec.Command(command, args...)
	cmd.Env = append(cmd.Environ(), c.commandEnv...)
	cmd.Dir = c.commandDir
	return c.Connect(ctx, &sdk.CommandTransport{Command: cmd})
}

type headerTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for key, value := range t.headers {
		clone.Header.Set(key, value)
	}
	return t.base.RoundTrip(clone)
}

// Session is a connected MCP session.
type Session struct {
	Session *sdk.ClientSession

	log log.Log
}

// Close closes the session.
func (s *Session) Close() error {
	return s.Session.Close()
}

// ListTools lists all tools, following pagination. ctx can be nil.
func (s *Session) ListTools(ctx context.Context) ([]*Tool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var tools []*Tool
	params := &sdk.ListToolsParams{}
	for {
		result, err := s.Session.ListTools(ctx, params)
		if err != nil {
			s.log.Error("MCP_CLIENT_LIST_TOOLS", err)
			return nil, err
		}
		tools = append(tools, result.Tools...)
		if result.NextCursor == "" {
			return tools, nil
		}
		params.Cursor = result.NextCursor
	}
}

// CallTool calls a tool with arguments (a struct or map). ctx can be nil.
func (s *Session) CallTool(ctx context.Context, name string, arguments interface{}) (*CallToolResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := s.Session.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		s.log.Error("MCP_CLIENT_CALL_TOOL", err)
	}
	return result, err
}

// CallToolInto calls a tool and decodes its structured output (or JSON text
// content) into out. A tool error result is returned as an error. ctx can
// be nil.
func (s *Session) CallToolInto(ctx context.Context, name string, arguments interface{}, out interface{}) error {
	result, err := s.CallTool(ctx, name, arguments)
	if err != nil {
		return err
	}
	if out == nil {
		err = errors.New("mcp out must be a non-nil pointer")
		s.log.Error("MCP_CLIENT_CALL_TOOL", err)
		return err
	}
	if result.IsError {
		err = fmt.Errorf("mcp tool %s failed: %s", name, textContent(result))
		s.log.Error("MCP_CLIENT_CALL_TOOL", err)
		return err
	}
	if result.StructuredContent != nil {
		// Structured content arrived as JSON, so marshaling cannot fail.
		raw, _ := json.Marshal(result.StructuredContent)
		if err := json.Unmarshal(raw, out); err != nil {
			s.log.Error("MCP_CLIENT_CALL_TOOL", err)
			return err
		}
		return nil
	}
	if err := json.Unmarshal([]byte(textContent(result)), out); err != nil {
		s.log.Error("MCP_CLIENT_CALL_TOOL", err)
		return err
	}
	return nil
}

func textContent(result *CallToolResult) string {
	var parts []string
	for _, content := range result.Content {
		if text, ok := content.(*sdk.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// ListPrompts lists all prompts, following pagination. ctx can be nil.
func (s *Session) ListPrompts(ctx context.Context) ([]*Prompt, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var prompts []*Prompt
	params := &sdk.ListPromptsParams{}
	for {
		result, err := s.Session.ListPrompts(ctx, params)
		if err != nil {
			s.log.Error("MCP_CLIENT_LIST_PROMPTS", err)
			return nil, err
		}
		prompts = append(prompts, result.Prompts...)
		if result.NextCursor == "" {
			return prompts, nil
		}
		params.Cursor = result.NextCursor
	}
}

// GetPrompt gets a prompt with arguments. ctx can be nil.
func (s *Session) GetPrompt(ctx context.Context, name string, arguments map[string]string) (*GetPromptResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := s.Session.GetPrompt(ctx, &sdk.GetPromptParams{Name: name, Arguments: arguments})
	if err != nil {
		s.log.Error("MCP_CLIENT_GET_PROMPT", err)
	}
	return result, err
}

// ListResources lists all resources, following pagination. ctx can be nil.
func (s *Session) ListResources(ctx context.Context) ([]*Resource, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var resources []*Resource
	params := &sdk.ListResourcesParams{}
	for {
		result, err := s.Session.ListResources(ctx, params)
		if err != nil {
			s.log.Error("MCP_CLIENT_LIST_RESOURCES", err)
			return nil, err
		}
		resources = append(resources, result.Resources...)
		if result.NextCursor == "" {
			return resources, nil
		}
		params.Cursor = result.NextCursor
	}
}

// ListResourceTemplates lists all resource templates, following pagination.
// ctx can be nil.
func (s *Session) ListResourceTemplates(ctx context.Context) ([]*ResourceTemplate, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var templates []*ResourceTemplate
	params := &sdk.ListResourceTemplatesParams{}
	for {
		result, err := s.Session.ListResourceTemplates(ctx, params)
		if err != nil {
			s.log.Error("MCP_CLIENT_LIST_RESOURCE_TEMPLATES", err)
			return nil, err
		}
		templates = append(templates, result.ResourceTemplates...)
		if result.NextCursor == "" {
			return templates, nil
		}
		params.Cursor = result.NextCursor
	}
}

// ReadResource reads a resource by URI. ctx can be nil.
func (s *Session) ReadResource(ctx context.Context, uri string) (*ReadResourceResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	result, err := s.Session.ReadResource(ctx, &sdk.ReadResourceParams{URI: uri})
	if err != nil {
		s.log.Error("MCP_CLIENT_READ_RESOURCE", err)
	}
	return result, err
}
