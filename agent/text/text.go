// Package text is the messaging layer for the agent harness: one
// Session interface over text channels (SMS, RCS, iMessage and the
// like), mirroring agent/voice so a project picks its transport and
// keeps provider handling outside the library.
//
// This is a library, not a server: it owns no listener, provider
// connector, queue or rate limit. A project implements Channel over
// its own transport — for example a REST client to a messaging
// gateway that delivers inbound messages and accepts outbound ones —
// and Bridge pumps messages between that channel and a Session:
//
//	session, err := text.NewPipeline(harness).Connect(ctx, text.Config{
//	        SessionID: threadID,
//	})
//	err = text.Bridge(ctx, gatewayChannel, session)
//
// A gateway serving many senders on one channel uses Route
// instead: one session per sender, connected on first message.
//
// Logging follows the other modules: uppercase AGENT_TEXT_* scopes
// through github.com/kelchy/go-lib/log.
package text

import (
	"context"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/common"
)

// Message is one text turn, transport-agnostic. The project maps its
// channel's fields onto it; identifiers such as a sender or thread
// travel in Metadata, opaque to the library.
type Message struct {
	// ID is the transport message ID, opaque.
	ID string
	// Text is the message body.
	Text string
	// Metadata carries transport fields (sender, channel, thread),
	// opaque to the library.
	Metadata map[string]string
}

// Channel is the transport the project owns: a REST client to a
// messaging gateway, a WebSocket, a CLI. ReadMessage returns one
// inbound user message; WriteMessage sends one agent message.
// Implementations should unblock when ctx is done.
type Channel interface {
	ReadMessage(ctx context.Context) (Message, error)
	WriteMessage(ctx context.Context, msg Message) error
}

// EventType identifies a Session event.
type EventType string

const (
	// EventAgentMessage carries the agent's reply in Text.
	EventAgentMessage EventType = "agent_message"
	// EventToolCall reports a tool call before it executes.
	EventToolCall EventType = "tool_call"
	// EventTurnComplete marks the end of an agent turn; Usage is set
	// when reported.
	EventTurnComplete EventType = "turn_complete"
	// EventError carries a session error in Err.
	EventError EventType = "error"
	// EventClosed is the last event; the channel closes after it.
	EventClosed EventType = "closed"
)

// Event is one thing that happened on a Session.
type Event struct {
	Type     EventType
	Text     string          // EventAgentMessage
	ToolCall *agent.ToolCall // EventToolCall
	Usage    *agent.Usage    // EventTurnComplete
	Err      error           // EventError

	// ctx is the context of the session that produced the event,
	// carrying its invoke_agent span. Bridge writes replies in it
	// so an observed channel's send joins the turn's trace.
	// Sessions outside this package leave it nil and Bridge falls
	// back to its own context.
	ctx context.Context
}

// Session is one live text conversation, mirroring voice.Session.
// SendText and Close are safe to call concurrently with reading
// Events. Events is closed after EventClosed.
type Session interface {
	// SendText injects a user turn and asks the agent to respond.
	SendText(ctx context.Context, text string) error
	// Events delivers agent replies and lifecycle events.
	Events() <-chan Event
	// Close ends the session. It is idempotent.
	Close() error
}

// Config is the per-session setup a project supplies at Connect,
// mirroring voice.Config. Fields that are set override the
// pipeline's harness for this session only (the harness is cloned,
// see agent.Harness.With); unset fields keep the harness's own, so
// a project configures shared defaults once on the harness and
// per-conversation differences here. Nothing set here is ignored.
type Config struct {
	// Instructions is the system prompt for the conversation.
	// Empty keeps the harness's.
	Instructions string
	// Tools the agent may call, replacing the harness's tool set
	// for this session. Nil keeps the harness's; an empty non-nil
	// slice means no tools.
	Tools []agent.Tool
	// Approval gates tool calls. Nil keeps the harness's policy
	// (which allows every call unless the harness sets one).
	Approval agent.ApprovalFunc
	// Memory is the session history store, for example
	// agentconvex.FromEnv(), replacing the harness's for this
	// session. History is keyed by SessionID.
	Memory agent.Memory
	// Observer receives session spans. Nil emits nothing.
	Observer common.Observer
	// CaptureContent records message text on spans. Off by default.
	CaptureContent bool
	// AgentName names the agent on spans (gen_ai.agent.name).
	AgentName string
	// SessionID correlates memory and spans
	// (gen_ai.conversation.id).
	SessionID string
}

func (c Config) observer() common.Observer {
	if c.Observer == nil {
		return common.NoopObserver{}
	}
	return c.Observer
}

// sessionSpan starts the invoke_agent span for a text session.
func sessionSpan(ctx context.Context, cfg Config) (context.Context, func(error)) {
	if ctx == nil {
		ctx = context.Background()
	}
	attrs := []common.Attr{
		common.StringAttr("gen_ai.operation.name", "invoke_agent"),
		common.StringAttr("agent.modality", "text"),
	}
	if cfg.AgentName != "" {
		attrs = append(attrs, common.StringAttr("gen_ai.agent.name", cfg.AgentName))
	}
	if cfg.SessionID != "" {
		attrs = append(attrs, common.StringAttr("gen_ai.conversation.id", cfg.SessionID))
	}
	name := "invoke_agent"
	if cfg.AgentName != "" {
		name += " " + cfg.AgentName
	}
	ctx, span := cfg.observer().Start(ctx, name, attrs...)
	return ctx, func(err error) {
		if err != nil {
			span.RecordError(err)
		}
		span.End()
	}
}

func truncate(value string) string {
	const limit = 4096
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "...[truncated]"
}
