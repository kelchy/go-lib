package voice

import (
	"context"
	"strings"
	"sync"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/log"
)

// memoryTurns is how many stored messages are replayed into a
// realtime session's instructions at Connect.
const memoryTurns = 20

// TranscriptMemory is the Config.Memory wiring for provider-native
// (realtime) sessions, which have no harness to load and save
// history: Connectors call StartMemory at Connect and Record each
// final transcript. Projects only set Config.Memory and
// Config.SessionID. The pipeline does not use it — its harness
// loads and saves through the same Memory instead.
type TranscriptMemory struct {
	memory    agent.Memory
	sessionID string
	log       log.Log

	mu      sync.Mutex
	history []agent.Message
}

// StartMemory loads cfg.Memory history for cfg.SessionID and
// returns the recorder plus the effective instructions: cfg's
// Instructions with the last 20 stored user/assistant turns
// appended as previous conversation, oldest first. With no Memory
// configured it returns a nil recorder (Record on it is a no-op)
// and the instructions unchanged. A load error fails Connect, so a
// session never starts amnesiac by accident.
func StartMemory(ctx context.Context, cfg Config, l log.Log) (*TranscriptMemory, string, error) {
	if cfg.Memory == nil {
		return nil, cfg.Instructions, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	history, err := cfg.Memory.Load(ctx, cfg.SessionID)
	if err != nil {
		l.Error("AGENT_VOICE_MEMORY_LOAD", err)
		return nil, "", err
	}
	recent := history
	if len(recent) > memoryTurns {
		recent = recent[len(recent)-memoryTurns:]
	}
	var lines []string
	for _, message := range recent {
		if message.Content != "" &&
			(message.Role == agent.RoleUser || message.Role == agent.RoleAssistant) {
			lines = append(lines, string(message.Role)+": "+message.Content)
		}
	}
	instructions := cfg.Instructions
	if len(lines) > 0 {
		previous := "Previous conversation (oldest first):\n" + strings.Join(lines, "\n")
		if instructions != "" {
			instructions += "\n\n"
		}
		instructions += previous
	}
	return &TranscriptMemory{
		memory: cfg.Memory, sessionID: cfg.SessionID, log: l, history: history,
	}, instructions, nil
}

// Record appends one final transcript to the loaded history and
// saves the whole history back, so the next session (on any
// instance sharing the store) replays it. Blank text is ignored
// and a nil recorder is a no-op. The save runs on a background
// context: a final transcript racing Close must still land. A save
// error is logged and returned for the connector to surface as a
// non-fatal EventError; the turn stays in history, so the next
// Record retries the save with it included.
func (m *TranscriptMemory) Record(role agent.Role, text string) error {
	if m == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.history = append(m.history, agent.Message{Role: role, Content: text})
	if err := m.memory.Save(context.Background(), m.sessionID, m.history); err != nil {
		m.log.Error("AGENT_VOICE_MEMORY_SAVE", err)
		return err
	}
	return nil
}
