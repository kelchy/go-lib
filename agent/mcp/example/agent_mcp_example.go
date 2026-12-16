package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/kelchy/go-lib/agent"
	agentmcp "github.com/kelchy/go-lib/agent/mcp"
	"github.com/kelchy/go-lib/mcp/client"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// echoModel is a stand-in provider adapter: it calls the MCP echo tool
// once, then answers with the tool result.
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

// echoSession stands in for a connected mcp/client session. Real projects
// pass the *client.Session from client.ConnectHTTP or ConnectCommand.
type echoSession struct{}

func (echoSession) ListTools(_ context.Context) ([]*client.Tool, error) {
	return []*client.Tool{{
		Name:        "echo",
		Description: "echo text back",
		InputSchema: map[string]interface{}{"type": "object"},
	}}, nil
}

func (echoSession) CallTool(_ context.Context, _ string, arguments interface{}) (*client.CallToolResult, error) {
	text := arguments.(map[string]interface{})["text"].(string)
	return &client.CallToolResult{
		Content: []sdk.Content{&client.TextContent{Text: text}},
	}, nil
}

func main() {
	harness, err := agentmcp.New(context.Background(), echoModel{}, echoSession{},
		agentmcp.WithAgentOptions(agent.WithSystemPrompt("be helpful")),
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
