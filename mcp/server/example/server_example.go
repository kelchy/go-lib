package main

import (
	"context"
	"log"
	"os"

	"github.com/kelchy/go-lib/mcp/server"
)

type greetIn struct {
	Name string `json:"name" jsonschema:"who to greet"`
}

type greetOut struct {
	Greeting string `json:"greeting"`
}

func main() {
	srv, err := server.New("example-server", "v1.0.0")
	if err != nil {
		log.Fatal(err)
	}
	server.AddTool(srv, &server.Tool{Name: "greet", Description: "greet someone"},
		func(_ context.Context, _ *server.CallToolRequest, in greetIn) (*server.CallToolResult, greetOut, error) {
			return nil, greetOut{Greeting: "hello " + in.Name}, nil
		})

	// Serve Streamable HTTP when an address is given, stdio otherwise.
	if addr := os.Getenv("MCP_ADDR"); addr != "" {
		log.Fatal(srv.RunHTTP(addr))
	}
	log.Fatal(srv.RunStdio(context.Background()))
}
