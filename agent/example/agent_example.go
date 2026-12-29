package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/kelchy/go-lib/agent"
)

// echoModel is a stand-in provider adapter: it calls the echo tool once,
// then answers with the tool result. Real projects use a provider module.
type echoModel struct{}

func (echoModel) Complete(_ context.Context, req agent.Request) (agent.Response, error) {
	last := req.Messages[len(req.Messages)-1]
	if last.Role == agent.RoleTool {
		return agent.Response{Message: agent.Message{Content: "tool said: " + last.Content}}, nil
	}
	return agent.Response{Message: agent.Message{ToolCalls: []agent.ToolCall{{
		ID: "1", Name: "echo", Arguments: json.RawMessage(`{"text":"hello"}`),
	}}}}, nil
}

func main() {
	harness, err := agent.New(echoModel{},
		agent.WithSystemPrompt("be helpful"),
		agent.WithTools(agent.FuncTool{
			ToolName:        "echo",
			ToolDescription: "echo text back",
			ToolSchema:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}}}`),
			Fn: func(_ context.Context, arguments json.RawMessage) (string, error) {
				return strings.ToUpper(string(arguments)), nil
			},
		}),
	)
	if err != nil {
		log.Fatal(err)
	}
	result, err := harness.Run(context.Background(), "say hello")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(result.Text)
}
