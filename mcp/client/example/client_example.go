package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/kelchy/go-lib/mcp/client"
)

func main() {
	ctx := context.Background()
	c, err := client.New("example-client", "v1.0.0")
	if err != nil {
		log.Fatal(err)
	}
	session, err := c.ConnectHTTP(ctx, os.Getenv("MCP_URL"))
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	tools, err := session.ListTools(ctx)
	if err != nil {
		log.Fatal(err)
	}
	for _, tool := range tools {
		fmt.Println("tool:", tool.Name)
	}
}
