// Command providers shows how a developer chooses a model provider for
// the agent harness: Anthropic, OpenAI or Gemini by swapping one
// constructor line, or several at once by composing harnesses.
//
//	go run ./example/providers -provider anthropic "your question"
//	go run ./example/providers -provider openai "your question"
//	go run ./example/providers -provider gemini "your question"
//	go run ./example/providers -provider both "your question"
//
// anthropic needs ANTHROPIC_API_KEY, openai needs OPENAI_API_KEY,
// gemini needs GEMINI_API_KEY, both needs the Anthropic and OpenAI
// keys. Models come from ANTHROPIC_MODEL / OPENAI_MODEL / GEMINI_MODEL.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/agent/anthropic"
	"github.com/kelchy/go-lib/agent/gemini"
	"github.com/kelchy/go-lib/agent/openai"
)

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// chooseOne is the whole provider decision: both connectors have the
// same shape, New(apiKey, model, opts...) returning an agent.Model, so
// the harness below never changes.
func chooseOne(provider string) (agent.Model, string, error) {
	switch provider {
	case "anthropic":
		model, err := anthropic.New("", envOr("ANTHROPIC_MODEL", "claude-sonnet-4-5"))
		return model, modelName(model, err), err
	case "openai":
		model, err := openai.New("", envOr("OPENAI_MODEL", "gpt-5"))
		return model, modelName(model, err), err
	case "gemini":
		model, err := gemini.New("", envOr("GEMINI_MODEL", "gemini-3.8-flash"))
		return model, modelName(model, err), err
	default:
		return nil, "", fmt.Errorf("unknown provider %q (anthropic, openai, gemini or both)", provider)
	}
}

func modelName(model interface{ Model() string }, err error) string {
	if err != nil {
		return ""
	}
	return model.Model()
}

func harnessFor(provider, system string, tools ...agent.Tool) (*agent.Harness, error) {
	model, name, err := chooseOne(provider)
	if err != nil {
		return nil, err
	}
	return agent.New(model,
		agent.WithSystemPrompt(system),
		agent.WithTools(tools...),
		agent.WithModelProvider(provider),
		agent.WithModelName(name),
	)
}

// chooseBoth composes the two providers in one program: an Anthropic
// harness leads, and an OpenAI harness is plugged into it as a subagent
// tool via agent.AsTool. Swap the two names to lead with OpenAI instead;
// nothing else changes.
func chooseBoth() (*agent.Harness, error) {
	child, err := harnessFor("openai",
		"You are a research subagent. Answer the input directly and concisely.")
	if err != nil {
		return nil, err
	}
	return harnessFor("anthropic",
		"You are the lead agent. Delegate research questions to the "+
			"openai_research tool, then answer from its result.",
		agent.AsTool("openai_research",
			"Ask the OpenAI subagent to research a question", child),
	)
}

func main() {
	provider := flag.String("provider", "anthropic", "anthropic, openai, gemini or both")
	flag.Parse()
	input := strings.Join(flag.Args(), " ")
	if input == "" {
		input = "Say hello and name the model answering."
	}

	var harness *agent.Harness
	var err error
	if *provider == "both" {
		harness, err = chooseBoth()
	} else {
		harness, err = harnessFor(*provider, "You are a concise support agent.")
	}
	if err != nil {
		log.Fatal(err)
	}
	result, err := harness.Run(context.Background(), input)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s\n[%d step(s), %d+%d tokens]\n",
		result.Text, result.Steps, result.Usage.InputTokens, result.Usage.OutputTokens)
}
