package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/agent/anthropic"
)

// Smoke test for the harness + Anthropic connector: interactive CLI chat
// with one tool. Requires ANTHROPIC_API_KEY; model from ANTHROPIC_MODEL.
func main() {
	modelName := os.Getenv("ANTHROPIC_MODEL")
	if modelName == "" {
		modelName = "claude-sonnet-4-5"
	}
	model, err := anthropic.New("", modelName)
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
		agent.WithModelProvider("anthropic"),
		agent.WithModelName(model.Model()),
	)
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("chat with", modelName, "- Ctrl-D to exit")
	scanner := bufio.NewScanner(os.Stdin)
	for {
		fmt.Print("> ")
		if !scanner.Scan() {
			fmt.Println()
			return
		}
		input := strings.TrimSpace(scanner.Text())
		if input == "" {
			continue
		}
		started := time.Now()
		result, err := harness.RunSession(context.Background(), "cli", input)
		if err != nil {
			log.Println("error:", err)
			continue
		}
		fmt.Printf("%s\n[%d step(s), %d+%d tokens, %s]\n",
			result.Text, result.Steps, result.Usage.InputTokens,
			result.Usage.OutputTokens, time.Since(started).Round(time.Millisecond))
	}
}
