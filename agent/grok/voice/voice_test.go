package voice

import (
	"net/http"
	"testing"
)

func TestNew(t *testing.T) {
	t.Setenv("XAI_API_KEY", "")
	if _, err := New("", "grok-voice-latest"); err == nil {
		t.Fatal("empty key")
	}
	t.Setenv("XAI_API_KEY", "env-key")
	client, err := New("", "grok-voice-latest",
		WithBaseURL("wss://example.invalid/v1/realtime"),
		WithHTTPClient(http.DefaultClient), WithLogger(""))
	if err != nil || client.Model() != "grok-voice-latest" {
		t.Fatalf("client %v", err)
	}
}
