// Command example runs a text session over a built-in channel:
//
//	go run .          stdin/stdout chat
//	go run . -rest    REST gateway channel: inbound webhook on
//	                  :8080/webhook, replies POSTed to
//	                  TEXT_GATEWAY_URL with TEXT_GATEWAY_API_KEY
//
// The gateway owns the provider (SMS, RCS, iMessage); the session
// and harness are identical either way.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/agent/gemini"
	"github.com/kelchy/go-lib/agent/text"
)

func main() {
	rest := flag.Bool("rest", false, "use the REST gateway channel instead of stdin")
	flag.Parse()

	model, err := gemini.New("", "") // GEMINI_API_KEY, library DefaultModel
	if err != nil {
		log.Fatal(err)
	}
	harness, err := agent.New(model,
		agent.WithSystemPrompt("You are a concise, friendly assistant."),
	)
	if err != nil {
		log.Fatal(err)
	}
	pipeline, err := text.NewPipeline(harness)
	if err != nil {
		log.Fatal(err)
	}
	// Config fields set here override the harness for this session:
	// memory could equally live on the harness, shared by sessions.
	session, err := pipeline.Connect(context.Background(), text.Config{
		SessionID: "demo",
		Memory:    agent.NewInMemoryMemory(),
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	var channel text.Channel
	if *rest {
		gateway, err := text.NewRESTChannel("", "") // TEXT_GATEWAY_URL / TEXT_GATEWAY_API_KEY
		if err != nil {
			log.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.Handle("/webhook", gateway.WebhookHandler())
		go func() { log.Fatal(http.ListenAndServe(":8080", mux)) }()
		channel = gateway
	} else {
		channel = text.NewStdinChannel(os.Stdin, os.Stdout)
	}
	if err := text.Bridge(context.Background(), channel, session); err != nil {
		log.Fatal(err)
	}
}
