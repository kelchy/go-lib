package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/agent/openai"
	"github.com/kelchy/go-lib/agent/text"
)

// Smoke test for the harness + OpenAI connector: interactive CLI chat
// with one tool, over the text layer's stdin channel. Requires
// OPENAI_API_KEY; the library DefaultModel (gpt-6.2-sol) uses Responses.
// Other named models use Chat Completions unless WithResponsesAPI is passed.
func main() {
	model, err := openai.New("", "")
	if err != nil {
		log.Fatal(err)
	}
	harness, err := agent.New(model,
		agent.WithSystemPrompt("You are a concise support agent. Use tools when they help."),
		agent.WithTools(agent.FuncTool{
			ToolName:        "current_time",
			ToolDescription: "Returns the current time in Singapore",
			ToolSchema:      json.RawMessage(`{"type":"object","properties":{}}`),
			Fn: func(_ context.Context, _ json.RawMessage) (string, error) {
				loc, _ := time.LoadLocation("Asia/Singapore")
				return time.Now().In(loc).Format(time.RFC1123), nil
			},
		}),
		agent.WithMemory(agent.NewInMemoryMemory()),
		agent.WithModelProvider("openai"),
		agent.WithModelName(model.Model()),
	)
	if err != nil {
		log.Fatal(err)
	}
	pipeline, err := text.NewPipeline(harness)
	if err != nil {
		log.Fatal(err)
	}
	session, err := pipeline.Connect(context.Background(), text.Config{SessionID: "cli"})
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	fmt.Println("chat with", model.Model(), "- Ctrl-D to exit")
	channel := text.NewStdinChannel(os.Stdin, os.Stdout, text.WithPrompt("\n> "))
	if err := text.Bridge(context.Background(), channel, session); err != nil {
		log.Fatal(err)
	}
}
