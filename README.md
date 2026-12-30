# go-lib

A modular Go framework for building services and AI agents with the least
code in your own application. Each piece — an agent harness, HTTP
server/client, database and messaging wrappers, observability, caching,
auth — is its own Go module, so you import only what you use and nothing
else enters your dependency graph.

The goal: your app should fit in a single file. Sensible defaults live in
the library, environment variables are reserved for secrets and endpoints,
and cross-cutting concerns such as tracing are opt-in — plug them in with
one line, or skip them and import nothing extra.

This is a library, not a server: go-lib owns the reusable mechanics (run
loops, transports, wrappers), your project owns prompts, tools, policy,
routing and state.

## Quick start

An AI agent with tool calling, in one file:

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/kelchy/go-lib/agent"
	"github.com/kelchy/go-lib/agent/gemini"
)

func main() {
	model, err := gemini.New("", "") // GEMINI_API_KEY, library default model
	if err != nil {
		log.Fatal(err)
	}
	harness, err := agent.New(model,
		agent.WithSystemPrompt("You are a concise, friendly assistant."),
		agent.WithMemory(agent.NewInMemoryMemory()),
	)
	if err != nil {
		log.Fatal(err)
	}
	result, err := harness.RunSession(context.Background(), "demo", "Hello!")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(result.Text)
}
```

```bash
export GEMINI_API_KEY="..."
go mod init example && go mod tidy && go run .
```

Swap `agent/gemini` for `agent/anthropic`, `agent/openai` or `agent/grok`
to change provider — the harness code does not change. See
[`agent/README.md`](agent/README.md) and the runnable examples under
`agent/*/example`.

## Principles

- **Least lines, single file.** Defaults in the library, overridable in
  code. Environment variables only for secrets and deployment endpoints.
- **Opt-in everything.** Providers, MCP tools, memory stores and
  observability are adapters you import deliberately. Cores depend only on
  interfaces, so skipping a feature costs no import and no overhead.
- **Generic and reusable.** No project- or organisation-specific types,
  names or assumptions anywhere; channels are named for their transport
  (REST, stdin), never for a customer.
- **Library boundary.** Provider connectors, queues, rate limiting, client
  auth and call/session state belong to the consuming project; go-lib
  provides the generic interface and built-in transports.
- **Tested.** Every package aims for 100% unit-test coverage, run with the
  race detector; the linter version is pinned per module.

## Modules

Import path is `github.com/kelchy/go-lib/<module>`. Each module versions
and releases independently (see [Releases](#releases)).

### AI agents

| Module | Purpose |
|---|---|
| [`agent`](agent/README.md) | Agent harness: model/tool run loop, sessions and memory, approval policy, hooks, history compaction, structured output, subagents. Provider connectors are opt-in packages inside the module: `agent/anthropic`, `agent/openai` (Responses for its default model, Chat Completions for other models, opt-in compatible Responses API), `agent/gemini`, `agent/grok` (text), `agent/openai/voice`, `agent/grok/voice`, `agent/gemini/voice` (realtime speech), `agent/voice` and `agent/text` (generic session/channel layers with stdin and REST channels, per-sender routing, REST setup options for opt-in quiet-period grouping and bounded message-ID deduplication), `agent/mcp` (MCP tools as agent tools), `agent/convex` (shared session memory in Convex), `agent/fallback` (optional backup model when the primary fails, per model call). |
| [`mcp/client`](mcp/client/README.md) | Model Context Protocol client over Streamable HTTP or a stdio subprocess: call tools, read resources and prompts. |
| [`mcp/server`](mcp/server/README.md) | MCP server: register tools, prompts and resources; serve over stdio or mount on an existing router. |

### Services and infrastructure

| Module | Purpose |
|---|---|
| [`http/server`](http/server/README.md) | HTTP router/server with middleware (including optional outer middleware before CORS, client IP resolution and observation), CORS, static files, h2c, graceful shutdown with draining, connection timeouts, opt-in observability (incoming trace context trusted from internal/private sources by default, dropped from public clients, overridable), spoof-proof client IP (RemoteAddr by default, opt-in trusted-proxy X-Forwarded-For). |
| [`http/client`](http/client/README.md) | HTTP client with rate limiting, optional response size limits, and opt-in observability (client spans, duration histogram, trace propagation). |
| [`mongo`](mongo/README.md) | MongoDB wrapper with ObjectID helpers, driver-free index and atomic claim options, field projection on reads, callback transactions, plus optional command spans and duration metrics. |
| [`redis`](redis/README.md) | Redis client: get/set with TTL, keys, distributed lock/unlock, TLS client certificates. |
| [`convex`](convex/README.md) | Convex HTTP API client: call deployed query/mutation/action functions, with optional pub/sub for session-owner messages and opt-in per-call observability through `common.Observer` (client span + `convex.call.duration` histogram, no args or secrets recorded). |
| [`rmq/publisher`](rmq/publisher/README.md) | RabbitMQ publisher, simpler and safer than the raw client. |
| [`rmq/consumer`](rmq/consumer/README.md) | RabbitMQ consumer with the same shape as the publisher. |
| [`cache`](cache/README.md) | Generic cache in front of a slow or unreliable source: Fallback, TTL and Periodic modes (opt-in replacing refresh, opt-in negative caching, opt-in bounded in-memory store), singleflight, bounded load timeout, in-memory by default, optional Redis-backed store (`cache/redisstore`) that keeps Redis out of in-memory users' builds. |
| [`schedule`](schedule/README.md) | Occurrence calculation from explicit instants: one-off and interval schedules, daylight-saving safe. |
| [`auth`](auth/README.md) | Identity primitives: Google ID-token verification, AWS ALB JWT signing/validation, audience-bound session tokens. The app owns authorization and sessions. |

### Cross-cutting

| Module | Purpose |
|---|---|
| [`otel`](otel/README.md) | OpenTelemetry singleton: one client owns tracer/meter providers and the OTLP/HTTP exporter, plugs into every go-lib observer hook, trace context IDs, counters, failed-export handler, optional Prometheus scrape endpoint. |
| [`common`](common/README.md) | Shared contracts, notably `common.Observer` — the dependency-free observability interface packages accept, so cores import no OpenTelemetry. |
| [`log`](log/README.md) | Scoped structured logging used across go-lib (`AGENT_*`, `OTEL_*`, …), plain or JSON. |

## Observability

Observability is opt-in and nil by default. Packages that can emit
telemetry (agent, http/server, http/client, cache, agent/text) accept a
`common.Observer`; the `otel` module's singleton implements it:

```go
obs, err := otel.NewWithOptions(ctx, "", // OTEL_EXPORTER_OTLP_ENDPOINT / _TOKEN from env
	otel.WithServiceName("my-service"),
)
defer obs.Shutdown(ctx)

harness, err := agent.New(model, agent.WithObserver(obs))
router.SetObserver(obs)
```

Spans and metrics follow the OpenTelemetry semantic conventions (GenAI
for agents, HTTP for server/client). Headers, query strings, bodies and
raw paths are never recorded; agent content capture is off by default.
Metrics push over OTLP, or expose `obs.PrometheusHandler()` at `/metrics`
for Prometheus/Alloy scraping with `otel.WithPrometheus()` — traces still
push. Skip the singleton entirely and your build imports no OpenTelemetry.

Use `obs.StartRoot(ctx, "work")` to start a new trace while keeping the
request's deadline and cancellation. Use `otel.IsRecording(ctx)` to check
whether the current span can still accept data.

## Requirements

- Go 1.27.0 or later (all modules standardise on the same Go version;
  upgrades bump Go and the pinned linter together, with a minor version
  bump per changed module).

## Releases

Each module is versioned independently by the `//vX.Y.Z` comment on the
first line of its `go.mod`, and released through a `<module>/<major.minor>`
release branch — merging to that branch tags `<module>/vX.Y.Z` and
publishes the GitHub release. There are no manual tags. Depend on modules
with normal Go version pins, e.g.:

```bash
go get github.com/kelchy/go-lib/agent@v0.3.0
```

## Development

```bash
make test            # all modules in the root Makefile
make test-agent      # one module (lint + tests)
```

Each module's own `Makefile` pins golangci-lint and runs its tests with
the race detector and coverage. See [`AGENTS.md`](AGENTS.md) for the
repository rules.

## Licence

[MIT](LICENSE)
