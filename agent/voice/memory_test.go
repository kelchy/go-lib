package voice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/log"
)

type fakeMemory struct {
	history []agent.Message
	loadErr error
	saveErr error
	saved   []agent.Message
}

func (m *fakeMemory) Load(context.Context, string) ([]agent.Message, error) {
	return m.history, m.loadErr
}

func (m *fakeMemory) Save(_ context.Context, _ string, messages []agent.Message) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	m.saved = append([]agent.Message(nil), messages...)
	return nil
}

func TestStartMemory(t *testing.T) {
	l, _ := log.New("")
	// No memory: nil recorder, instructions unchanged, Record no-ops.
	recorder, instructions, err := StartMemory(nil, Config{Instructions: "Be brief."}, l) //nolint:staticcheck // nil ctx is part of the API contract
	if err != nil || recorder != nil || instructions != "Be brief." {
		t.Fatalf("no memory %v %q %v", recorder, instructions, err)
	}
	if err := recorder.Record(agent.RoleUser, "hi"); err != nil {
		t.Fatal(err)
	}
	// Load error fails.
	broken := &fakeMemory{loadErr: errors.New("store down")}
	if _, _, err := StartMemory(context.Background(),
		Config{Memory: broken, SessionID: "s"}, l); err == nil {
		t.Fatal("load error accepted")
	}
	// Last 20 messages replay, user/assistant with content only.
	var history []agent.Message
	for i := 0; i < 25; i++ {
		history = append(history, agent.Message{
			Role: agent.RoleUser, Content: fmt.Sprintf("turn-%d", i),
		})
	}
	history = append(history,
		agent.Message{Role: agent.RoleTool, Content: "tool noise"},
		agent.Message{Role: agent.RoleAssistant, Content: ""},
		agent.Message{Role: agent.RoleAssistant, Content: "latest"},
	)
	memory := &fakeMemory{history: history}
	recorder, instructions, err = StartMemory(context.Background(), Config{
		Instructions: "Be brief.", Memory: memory, SessionID: "s",
	}, l)
	if err != nil || recorder == nil {
		t.Fatalf("start %v %v", recorder, err)
	}
	if !strings.HasPrefix(instructions, "Be brief.\n\nPrevious conversation (oldest first):\n") ||
		strings.Contains(instructions, "turn-7") || !strings.Contains(instructions, "user: turn-8") ||
		strings.Contains(instructions, "tool noise") ||
		!strings.HasSuffix(instructions, "assistant: latest") {
		t.Fatalf("instructions %q", instructions)
	}
	// Empty instructions: previous conversation stands alone; no
	// history: instructions stay empty.
	_, instructions, err = StartMemory(context.Background(), Config{
		Memory: &fakeMemory{history: history[len(history)-1:]}, SessionID: "s",
	}, l)
	if err != nil || instructions != "Previous conversation (oldest first):\nassistant: latest" {
		t.Fatalf("bare instructions %q %v", instructions, err)
	}
	_, instructions, err = StartMemory(nil, Config{ //nolint:staticcheck // nil ctx is part of the API contract
		Memory: &fakeMemory{}, SessionID: "s",
	}, l)
	if err != nil || instructions != "" {
		t.Fatalf("empty history %q %v", instructions, err)
	}
}

func TestTranscriptMemoryRecord(t *testing.T) {
	l, _ := log.New("")
	memory := &fakeMemory{history: []agent.Message{
		{Role: agent.RoleUser, Content: "before"},
	}}
	recorder, _, err := StartMemory(context.Background(),
		Config{Memory: memory, SessionID: "s"}, l)
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.Record(agent.RoleUser, "  "); err != nil || memory.saved != nil {
		t.Fatalf("blank record %v %v", err, memory.saved)
	}
	if err := recorder.Record(agent.RoleUser, "hello"); err != nil {
		t.Fatal(err)
	}
	if len(memory.saved) != 2 || memory.saved[1].Content != "hello" {
		t.Fatalf("saved %v", memory.saved)
	}
	// Save error surfaces; the turn is kept, so the next successful
	// save includes it exactly once.
	memory.saveErr = errors.New("store down")
	if err := recorder.Record(agent.RoleAssistant, "hi there"); err == nil {
		t.Fatal("save error swallowed")
	}
	memory.saveErr = nil
	if err := recorder.Record(agent.RoleUser, "again"); err != nil {
		t.Fatal(err)
	}
	if len(memory.saved) != 4 || memory.saved[2].Content != "hi there" ||
		memory.saved[3].Content != "again" {
		t.Fatalf("saved after retry %v", memory.saved)
	}
}
