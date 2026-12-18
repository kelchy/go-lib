// Package agentmcp bridges an MCP client session into the agent harness:
// it adapts the tools an MCP server exposes into agent.Tool values, and
// offers a convenience constructor that wires them into a harness in one
// call.
//
// It is part of the agent module, not a separate module. Projects that do
// not import this package do not compile the MCP client or SDK; projects
// that want MCP tools opt in by importing it:
//
//	import "github.com/kelchy/go-lib/agent/mcp"
//
// Logging follows the other packages: uppercase AGENT_MCP_* scopes through
// github.com/kelchy/go-lib/log.
package agentmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/log"
	"github.com/kelchy/go-lib/mcp/client"
)

// Session is the slice of an MCP client session the bridge needs.
// *client.Session from github.com/kelchy/go-lib/mcp/client satisfies it.
type Session interface {
	ListTools(ctx context.Context) ([]*client.Tool, error)
	CallTool(ctx context.Context, name string, arguments interface{}) (*client.CallToolResult, error)
}

var _ Session = (*client.Session)(nil)

type config struct {
	prefix    string
	extra     []agent.Tool
	agentOpts []agent.Option
	logType   string
}

// Option configures the bridge.
type Option func(*config)

// WithPrefix prefixes every adapted tool name, for example "github_" when
// tools from several MCP servers share one harness and names could clash.
// The original name is still used when calling the server.
func WithPrefix(prefix string) Option {
	return func(c *config) { c.prefix = prefix }
}

// WithTools adds local (non-MCP) tools alongside the adapted MCP tools in
// New. It has no effect on Tools, which returns only the MCP tools.
func WithTools(tools ...agent.Tool) Option {
	return func(c *config) { c.extra = append(c.extra, tools...) }
}

// WithAgentOptions passes options through to agent.New in New, for example
// agent.WithInstructionsFile or agent.WithMaxSteps. Do not pass
// agent.WithTools here; use WithTools so local and MCP tools are merged
// instead of one replacing the other.
func WithAgentOptions(opts ...agent.Option) Option {
	return func(c *config) { c.agentOpts = append(c.agentOpts, opts...) }
}

// WithLogger changes the logger mode.
func WithLogger(logType string) Option {
	return func(c *config) { c.logType = logType }
}

func configure(opts []Option) (config, log.Log, error) {
	var cfg config
	for _, opt := range opts {
		opt(&cfg)
	}
	l, err := log.New(cfg.logType)
	return cfg, l, err
}

// Tools lists the session's MCP tools once and adapts each into an
// agent.Tool. The list is a snapshot: tools the server adds later are not
// picked up until Tools is called again. ctx can be nil.
func Tools(ctx context.Context, session Session, opts ...Option) ([]agent.Tool, error) {
	cfg, l, err := configure(opts)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if session == nil {
		err = errors.New("agent mcp session must not be nil")
		l.Error("AGENT_MCP_TOOLS", err)
		return nil, err
	}
	listed, err := session.ListTools(ctx)
	if err != nil {
		l.Error("AGENT_MCP_TOOLS", err)
		return nil, err
	}
	tools := make([]agent.Tool, 0, len(listed))
	seen := map[string]bool{}
	for _, listedTool := range listed {
		if listedTool == nil || strings.TrimSpace(listedTool.Name) == "" {
			err = errors.New("agent mcp tool must have a name")
			l.Error("AGENT_MCP_TOOLS", err)
			return nil, err
		}
		name := cfg.prefix + listedTool.Name
		if seen[name] {
			err = fmt.Errorf("agent mcp tool %q listed twice", name)
			l.Error("AGENT_MCP_TOOLS", err)
			return nil, err
		}
		seen[name] = true
		schema, err := toolSchema(listedTool)
		if err != nil {
			l.Error("AGENT_MCP_TOOLS", err)
			return nil, err
		}
		tools = append(tools, &tool{
			session:     session,
			name:        name,
			remoteName:  listedTool.Name,
			description: listedTool.Description,
			schema:      schema,
			log:         l,
		})
	}
	l.Out("AGENT_MCP_TOOLS", fmt.Sprintf("adapted %d tools", len(tools)))
	return tools, nil
}

func toolSchema(listedTool *client.Tool) (json.RawMessage, error) {
	if listedTool.InputSchema == nil {
		return json.RawMessage(`{"type":"object"}`), nil
	}
	schema, err := json.Marshal(listedTool.InputSchema)
	if err != nil {
		return nil, fmt.Errorf("agent mcp tool %q schema: %w", listedTool.Name, err)
	}
	return schema, nil
}

// New is the convenience constructor: list the session's MCP tools, merge
// any local tools from WithTools, and initialise a harness with them. It is
// exactly Tools plus agent.New; use those directly when composing several
// sessions or tool sources by hand. ctx can be nil.
func New(ctx context.Context, model agent.Model, session Session, opts ...Option) (*agent.Harness, error) {
	cfg, l, err := configure(opts)
	if err != nil {
		return nil, err
	}
	mcpTools, err := Tools(ctx, session, opts...)
	if err != nil {
		return nil, err
	}
	all := append(mcpTools, cfg.extra...)
	agentOpts := append([]agent.Option{agent.WithTools(all...)}, cfg.agentOpts...)
	harness, err := agent.New(model, agentOpts...)
	if err != nil {
		l.Error("AGENT_MCP_NEW", err)
		return nil, err
	}
	return harness, nil
}

// tool adapts one MCP tool to agent.Tool.
type tool struct {
	session     Session
	name        string
	remoteName  string
	description string
	schema      json.RawMessage
	log         log.Log
}

func (t *tool) Name() string { return t.name }

func (t *tool) Description() string { return t.description }

func (t *tool) Schema() json.RawMessage { return t.schema }

// Call invokes the MCP tool. Arguments arrive as JSON from the model and
// are forwarded as a decoded value; the result's text content is returned,
// with structured content as JSON when there is no text. A tool error
// result is returned as an error, which the harness feeds back to the
// model. ctx can be nil.
func (t *tool) Call(ctx context.Context, arguments json.RawMessage) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var decoded interface{}
	if len(arguments) == 0 {
		decoded = map[string]interface{}{}
	} else if err := json.Unmarshal(arguments, &decoded); err != nil {
		t.log.Error("AGENT_MCP_CALL", err)
		return "", fmt.Errorf("agent mcp tool %q arguments: %w", t.name, err)
	}
	result, err := t.session.CallTool(ctx, t.remoteName, decoded)
	if err != nil {
		t.log.Error("AGENT_MCP_CALL", err)
		return "", err
	}
	text := resultText(result)
	if result.IsError {
		err = fmt.Errorf("agent mcp tool %q failed: %s", t.name, text)
		t.log.Error("AGENT_MCP_CALL", err)
		return text, err
	}
	return text, nil
}

func resultText(result *client.CallToolResult) string {
	var parts []string
	for _, content := range result.Content {
		if text, ok := content.(*client.TextContent); ok {
			parts = append(parts, text.Text)
		} else {
			// Non-text content (image, audio, resource) cannot be fed to
			// the model as text; mark it instead of inlining base64 data.
			parts = append(parts, "[non-text MCP content omitted]")
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	if result.StructuredContent != nil {
		// Structured content arrived as JSON, so marshaling cannot fail.
		raw, _ := json.Marshal(result.StructuredContent)
		return string(raw)
	}
	return ""
}
