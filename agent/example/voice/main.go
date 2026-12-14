// Command voice is a minimal voice-agent example: pick any one
// realtime provider with -provider, connect, greet, and print
// transcripts as the agent speaks. A real project replaces the
// greeting with voice.Bridge over its own media transport.
//
//	go run ./example/voice -provider openai   # OPENAI_API_KEY
//	go run ./example/voice -provider grok     # XAI_API_KEY
//	go run ./example/voice -provider gemini   # GEMINI_API_KEY
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sort"
	"time"

	geminivoice "github.com/kelchy/go-lib/agent/gemini/voice"
	grokvoice "github.com/kelchy/go-lib/agent/grok/voice"
	openaivoice "github.com/kelchy/go-lib/agent/openai/voice"
	"github.com/kelchy/go-lib/agent/voice"
)

// connector is the one-line provider choice: every realtime connector
// connects the same way, so adding a provider is one registry entry.
type connector interface {
	Connect(ctx context.Context, cfg voice.Config) (voice.Session, error)
}

var providers = map[string]func() (connector, error){
	"openai": func() (connector, error) { return openaivoice.New("", "gpt-realtime") },
	"grok":   func() (connector, error) { return grokvoice.New("", "grok-voice-latest") },
	"gemini": func() (connector, error) { return geminivoice.New("", "gemini-4-live") },
}

func main() {
	name := flag.String("provider", "openai", "voice provider to use")
	flag.Parse()

	build, ok := providers[*name]
	if !ok {
		names := make([]string, 0, len(providers))
		for provider := range providers {
			names = append(names, provider)
		}
		sort.Strings(names)
		fmt.Fprintf(os.Stderr, "unknown provider %q, choose one of %v\n", *name, names)
		os.Exit(2)
	}
	client, err := build()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, voice.Config{
		Instructions: "You are a friendly support agent. Keep answers short.",
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer func() { _ = session.Close() }()

	// A real project pumps caller audio in with voice.Bridge; here the
	// agent just greets, and we print what it says.
	if err := session.SendText(ctx, "Greet the caller and ask how you can help."); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	audioBytes := 0
	for event := range session.Events() {
		switch event.Type {
		case voice.EventAudio:
			audioBytes += len(event.Audio) // play this in a real project
		case voice.EventAgentTranscript:
			if event.Final {
				fmt.Println("agent:", event.Text)
			}
		case voice.EventUserTranscript:
			if event.Final {
				fmt.Println("caller:", event.Text)
			}
		case voice.EventTurnComplete:
			fmt.Printf("turn complete, %d audio bytes\n", audioBytes)
			return
		case voice.EventError:
			fmt.Fprintln(os.Stderr, event.Err)
			os.Exit(1)
		case voice.EventClosed:
			return
		}
	}
}
