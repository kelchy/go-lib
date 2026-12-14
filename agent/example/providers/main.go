// Command providers shows how a developer chooses model providers for
// the agent harness: one, two, three or more, in any combination. The
// first provider listed leads; every other provider is plugged into it
// as a subagent tool via agent.AsTool.
//
//	go run ./example/providers -providers anthropic "your question"
//	go run ./example/providers -providers anthropic,openai "your question"
//	go run ./example/providers -providers anthropic,openai,gemini,grok "your question"
//
// Keys come from ANTHROPIC_API_KEY, OPENAI_API_KEY, GEMINI_API_KEY and XAI_API_KEY. Models come from ANTHROPIC_MODEL / OPENAI_MODEL / GEMINI_MODEL / GROK_MODEL.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/agent/anthropic"
	"github.com/kelchy/go-lib/agent/gemini"
	"github.com/kelchy/go-lib/agent/grok"
	"github.com/kelchy/go-lib/agent/openai"
)

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// providers is the registry of available connectors. Every connector
// has the same shape, New(apiKey, model, opts...) returning an
// agent.Model, so adding a provider — including a future open-source
// model connector — is one entry here; nothing else changes.
var providers = map[string]func() (agent.Model, error){
	"anthropic": func() (agent.Model, error) {
		return anthropic.New("", envOr("ANTHROPIC_MODEL", "claude-sonnet-4-5"))
	},
	"openai": func() (agent.Model, error) {
		return openai.New("", envOr("OPENAI_MODEL", "gpt-5"))
	},
	"gemini": func() (agent.Model, error) {
		return gemini.New("", envOr("GEMINI_MODEL", "gemini-3.8-flash"))
	},
	"grok": func() (agent.Model, error) {
		return grok.New("", envOr("GROK_MODEL", "grok-4.7"))
	},
}

func providerNames() string {
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func harnessFor(name, system string, tools ...agent.Tool) (*agent.Harness, error) {
	newModel, ok := providers[name]
	if !ok {
		return nil, fmt.Errorf("unknown provider %q (choose from %s)", name, providerNames())
	}
	model, err := newModel()
	if err != nil {
		return nil, err
	}
	modelName := ""
	if named, ok := model.(interface{ Model() string }); ok {
		modelName = named.Model()
	}
	return agent.New(model,
		agent.WithSystemPrompt(system),
		agent.WithTools(tools...),
		agent.WithModelProvider(name),
		agent.WithModelName(modelName),
	)
}

// build composes the chosen providers: the first leads, the rest are
// subagents it can delegate to. One name is a single-model agent; two,
// three or more compose the same way.
func build(names []string) (*agent.Harness, error) {
	tools := make([]agent.Tool, 0, len(names)-1)
	for _, name := range names[1:] {
		child, err := harnessFor(name,
			"You are a research subagent. Answer the input directly and concisely.")
		if err != nil {
			return nil, err
		}
		tools = append(tools, agent.AsTool(name+"_research",
			"Ask the "+name+" subagent to research a question", child))
	}
	system := "You are a concise support agent."
	if len(tools) > 0 {
		system = "You are the lead agent. Delegate research questions to " +
			"your subagent tools, then answer from their results."
	}
	return harnessFor(names[0], system, tools...)
}

func main() {
	chosen := flag.String("providers", "anthropic",
		"comma-separated providers, first leads, rest are subagents: "+providerNames())
	flag.Parse()
	input := strings.Join(flag.Args(), " ")
	if input == "" {
		input = "Say hello and name the model answering."
	}

	names := strings.Split(*chosen, ",")
	for i := range names {
		names[i] = strings.TrimSpace(names[i])
	}
	harness, err := build(names)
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
