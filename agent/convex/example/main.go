// Command example shows Convex-backed session memory: extract the
// prepped Convex schema/functions, deploy them, set the environment,
// and add one line to the harness.
//
//	go run github.com/kelchy/go-lib/agent/convex/example@v0.1.9 -write-template ./convex
//	npx convex deploy # your Convex CLI/auth
//	CONVEX_URL=https://<deployment>.convex.cloud \
//	CONVEX_DEPLOY_KEY=<deploy key> \
//	go run github.com/kelchy/go-lib/agent/convex/example@v0.1.9
package main

import (
	"context"
	"flag"
	"fmt"
	"log"

	"github.com/kelchy/go-lib/agent"
	agentconvex "github.com/kelchy/go-lib/agent/convex"
)

// echoModel is a stand-in provider adapter.
type echoModel struct{}

func (echoModel) Complete(_ context.Context, req agent.Request) (agent.Response, error) {
	last := req.Messages[len(req.Messages)-1]
	return agent.Response{Message: agent.Message{
		Content: fmt.Sprintf("heard %q (%d messages in history)", last.Content, len(req.Messages)),
	}}, nil
}

func main() {
	writeTemplate := flag.String("write-template", "", "extract the prepped Convex schema/functions into this convex/ directory and exit")
	flag.Parse()
	if *writeTemplate != "" {
		if err := agentconvex.WriteTemplate(*writeTemplate); err != nil {
			log.Fatal(err)
		}
		fmt.Println("wrote schema.ts and agentMemory.ts to", *writeTemplate)
		fmt.Println("next: npx convex deploy, then set CONVEX_URL and CONVEX_DEPLOY_KEY")
		return
	}

	harness, err := agent.New(echoModel{},
		agent.WithMemory(agentconvex.FromEnv()), // the one line
	)
	if err != nil {
		log.Fatal(err)
	}
	result, err := harness.RunSession(context.Background(), "demo-session", "hello")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(result.Text)
}
