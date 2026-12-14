package openai

import (
	"net/http"
	"testing"
)

func TestNew(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	if _, err := New("", "gpt-realtime"); err == nil {
		t.Fatal("empty key")
	}
	t.Setenv("OPENAI_API_KEY", "env-key")
	client, err := New("", "gpt-realtime",
		WithBaseURL("wss://example.invalid/v1/realtime"),
		WithHTTPClient(http.DefaultClient), WithLogger(""))
	if err != nil || client.Model() != "gpt-realtime" {
		t.Fatalf("client %v", err)
	}
}
