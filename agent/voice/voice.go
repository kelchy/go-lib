// Package voice is the realtime voice layer for the agent harness: one
// Session interface over speech-to-speech provider connections and over
// a speech-to-text -> harness -> text-to-speech pipeline, so a project
// picks a voice provider in one line and keeps its own transport.
//
// Provider connectors are packages inside the agent module, opt-in by
// import like agent/anthropic and agent/mcp:
//
//	client, err := openaivoice.New("", "gpt-realtime") // agent/openai/voice
//	client, err := grokvoice.New("", "grok-voice")    // agent/grok/voice
//	client, err := geminivoice.New("", "gemini-4-live") // agent/gemini/voice
//	session, err := client.Connect(ctx, voice.Config{
//	        Instructions: "You are a support agent.",
//	        Tools:        tools,
//	        Memory:       agentconvex.FromEnv(), // optional, with SessionID
//	        SessionID:    threadID,
//	})
//
// This is a library, not a server: it owns no listener, call state or
// media transport. A project feeds caller audio with SendAudio, plays
// EventAudio back, and maps its own transport (WebSocket frames, RTP,
// a microphone) onto those two directions — Bridge does that pumping
// for frame-based transports. Tool calls from the provider execute
// through the same agent.Tool values, approval policy and observer as
// the text harness.
//
// Logging follows the other modules: uppercase AGENT_VOICE_* scopes
// through github.com/kelchy/go-lib/log.
package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/common"
	"github.com/kelchy/go-lib/log"
)

// EventType identifies a Session event.
type EventType string

const (
	// EventAudio carries agent speech in Session.OutputFormat.
	EventAudio EventType = "audio"
	// EventUserTranscript carries recognised caller speech; Final marks
	// the completed utterance, otherwise it is a partial.
	EventUserTranscript EventType = "user_transcript"
	// EventAgentTranscript carries the agent's spoken text; Final marks
	// the completed turn.
	EventAgentTranscript EventType = "agent_transcript"
	// EventToolCall reports a provider tool call before it executes.
	// Execution and the reply to the provider are handled by the
	// session; the event is for observability in the project.
	EventToolCall EventType = "tool_call"
	// EventInterrupted means the caller barged in: stop playing queued
	// agent audio immediately (Bridge calls Media.Flush for you).
	EventInterrupted EventType = "interrupted"
	// EventDTMF carries a keypad digit when the transport or provider
	// reports one.
	EventDTMF EventType = "dtmf"
	// EventTurnComplete marks the end of an agent turn.
	EventTurnComplete EventType = "turn_complete"
	// EventError carries a non-fatal or fatal session error in Err.
	EventError EventType = "error"
	// EventClosed is the last event; the channel closes after it.
	EventClosed EventType = "closed"
)

// Event is one thing that happened on a Session.
type Event struct {
	Type     EventType
	Audio    []byte          // EventAudio, in the session output format
	Text     string          // transcripts
	Final    bool            // transcript is complete
	ToolCall *agent.ToolCall // EventToolCall
	Digit    string          // EventDTMF
	Usage    *agent.Usage    // set on EventTurnComplete when reported
	Err      error           // EventError
}

// Session is one live voice conversation. SendAudio, SendText,
// Interrupt and Close are safe to call concurrently with reading
// Events. Events is closed after EventClosed.
type Session interface {
	// SendAudio feeds caller audio in InputFormat.
	SendAudio(ctx context.Context, audio []byte) error
	// SendText injects a text turn (a greeting, a keypad entry, an
	// instruction) and asks the agent to respond.
	SendText(ctx context.Context, text string) error
	// Interrupt stops the agent speaking (barge-in from the project
	// side, for example on a keypad press).
	Interrupt(ctx context.Context) error
	// Events delivers agent audio, transcripts and lifecycle events.
	Events() <-chan Event
	// InputFormat is the format SendAudio expects.
	InputFormat() Format
	// OutputFormat is the format EventAudio carries.
	OutputFormat() Format
	// Close ends the session. It is idempotent.
	Close() error
}

// Config is the per-session setup a project supplies at Connect.
// Zero values take provider defaults.
type Config struct {
	// Instructions is the system prompt for the conversation.
	Instructions string
	// Voice is the provider voice name, for example "alloy" or "Puck".
	Voice string
	// Language is a BCP-47 language hint, for example "en-US".
	Language string
	// Tools the agent may call; executed through the same agent.Tool
	// contract as the text harness.
	Tools []agent.Tool
	// Approval gates tool calls, as in agent.WithApproval. Nil allows
	// every call.
	Approval agent.ApprovalFunc
	// Memory is the session history store, for example
	// agentconvex.FromEnv(). It requires SessionID. Realtime
	// sessions load the last 20 stored turns into Instructions at
	// Connect and save each final user/agent transcript back; the
	// pipeline hands it to its harness instead, which loads and
	// saves the full history per turn. Nil keeps no history beyond
	// the live session (pipeline: the harness's own memory, if any).
	Memory agent.Memory
	// Observer receives session and tool spans. Nil emits nothing.
	Observer common.Observer
	// CaptureContent records transcripts and tool arguments/results on
	// spans. Off by default.
	CaptureContent bool
	// AgentName names the agent on spans (gen_ai.agent.name).
	AgentName string
	// SessionID correlates spans and Memory history
	// (gen_ai.conversation.id).
	SessionID string
	// InputFormat overrides the caller-audio format the session
	// accepts; the provider connector converts to its wire format.
	// Zero means the provider's native format.
	InputFormat Format
	// OutputFormat overrides the agent-audio format events carry; the
	// connector converts from its wire format. Zero means native.
	OutputFormat Format
	// ResumeHandle resumes a previous provider session when the
	// provider supports it (Gemini Live). Empty starts fresh.
	ResumeHandle string
}

// Observer returns the configured observer, or a no-op.
func (c Config) observer() common.Observer {
	if c.Observer == nil {
		return common.NoopObserver{}
	}
	return c.Observer
}

// Validate checks the config the connectors rely on.
func (c Config) Validate() error {
	if err := c.InputFormat.validateOptional(); err != nil {
		return fmt.Errorf("voice input format: %w", err)
	}
	if err := c.OutputFormat.validateOptional(); err != nil {
		return fmt.Errorf("voice output format: %w", err)
	}
	if _, err := ToolSpecs(c.Tools); err != nil {
		return err
	}
	if c.Memory != nil && c.SessionID == "" {
		return errors.New("voice memory requires session id")
	}
	return nil
}

// ToolSpecs converts tools to their model-facing specs, rejecting nil,
// unnamed and duplicate tools exactly like agent.New.
func ToolSpecs(tools []agent.Tool) ([]agent.ToolSpec, error) {
	seen := map[string]bool{}
	var specs []agent.ToolSpec
	for _, tool := range tools {
		if tool == nil || strings.TrimSpace(tool.Name()) == "" {
			return nil, errors.New("voice tool must have a name")
		}
		if seen[tool.Name()] {
			return nil, fmt.Errorf("voice tool %q registered twice", tool.Name())
		}
		seen[tool.Name()] = true
		schema := tool.Schema()
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		specs = append(specs, agent.ToolSpec{
			Name: tool.Name(), Description: tool.Description(), Schema: schema,
		})
	}
	return specs, nil
}

// ExecuteTool runs one provider tool call through the config's tools
// and approval policy, returning the text to send back to the
// provider. Unknown tools, denials and tool errors come back as text
// (marked by the caller where the provider supports it), never as a
// fatal error — the same contract as the text harness. The returned
// bool reports whether the result is an error.
func ExecuteTool(ctx context.Context, cfg Config, call agent.ToolCall, l log.Log) (string, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	attrs := []common.Attr{
		common.StringAttr("gen_ai.operation.name", "execute_tool"),
		common.StringAttr("gen_ai.tool.name", call.Name),
		common.StringAttr("gen_ai.tool.call.id", call.ID),
	}
	if cfg.CaptureContent {
		attrs = append(attrs, common.StringAttr("gen_ai.tool.call.arguments", truncate(string(call.Arguments))))
	}
	ctx, span := cfg.observer().Start(ctx, "execute_tool "+call.Name, attrs...)
	defer span.End()

	var tool agent.Tool
	for _, candidate := range cfg.Tools {
		if candidate != nil && candidate.Name() == call.Name {
			tool = candidate
			break
		}
	}
	if tool == nil {
		err := fmt.Errorf("unknown tool %q", call.Name)
		span.RecordError(err)
		l.Error("AGENT_VOICE_TOOL", err)
		return err.Error(), true
	}
	if cfg.Approval != nil {
		approved, err := cfg.Approval(ctx, call)
		if err != nil {
			span.RecordError(err)
			l.Error("AGENT_VOICE_APPROVAL", err)
			return "approval failed: " + err.Error(), true
		}
		if !approved {
			span.SetAttributes(common.BoolAttr("agent.tool.denied", true))
			l.Out("AGENT_VOICE_TOOL_DENIED", call.Name)
			return "tool call denied by policy", true
		}
	}
	output, err := tool.Call(ctx, call.Arguments)
	if err != nil {
		span.RecordError(err)
		l.Error("AGENT_VOICE_TOOL", err)
		return err.Error(), true
	}
	if cfg.CaptureContent {
		span.SetAttributes(common.StringAttr("gen_ai.tool.call.result", truncate(output)))
	}
	return output, false
}

func truncate(value string) string {
	const limit = 4096
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "...[truncated]"
}

// SessionSpan starts the invoke_agent span for a voice session and
// returns its context and end function. Connectors call it at Connect;
// end records the error, if any, and closes the span at Close.
func SessionSpan(ctx context.Context, cfg Config, provider, model string) (context.Context, func(error)) {
	if ctx == nil {
		ctx = context.Background()
	}
	attrs := []common.Attr{
		common.StringAttr("gen_ai.operation.name", "invoke_agent"),
		common.StringAttr("gen_ai.provider.name", provider),
		common.StringAttr("gen_ai.request.model", model),
		common.StringAttr("agent.modality", "voice"),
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
