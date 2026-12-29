# Agent Harness
Standard agentic run loop for go-lib projects: drive a model, dispatch its
tool calls, feed results back, repeat until the model answers or a limit is
hit.

The core depends only on interfaces, so it is replicable across projects:
model providers, tool sources (for example MCP servers via the mcp/client
module) and memory stores are adapters; projects differ in prompt, tools
and policy, never in loop mechanics, logging or safety plumbing.

Logging uses uppercase `AGENT_*` scopes through the log module, one line
per step with token usage.

## Usage
```
      import (
              "github.com/kelchy/go-lib/agent"
      )
```
- Initialize with a model adapter, instructions and tools
```
harness, e := agent.New(model,
        agent.WithInstructionsFile("AGENTS.md"),
        agent.WithTools(tools...),
        agent.WithMaxSteps(25),
        agent.WithToolTimeout(30*time.Second),
        agent.WithMemory(agent.NewInMemoryMemory()),
)
result, e := harness.Run(ctx, "summarise today's alerts")
// result.Text, result.Steps, result.Usage, result.ToolCalls
```
- Sessions keep history through the Memory interface
```
result, e := harness.RunSession(ctx, sessionID, input)
```
- Per-session variants clone the harness instead of rebuilding it:
  options replace the setting they name (`WithTools` adds,
  `WithToolSet` replaces), the original is unchanged
```
sessionHarness, e := harness.With(
        agent.WithSystemPrompt("You are a billing agent."),
        agent.WithMemory(agentconvex.FromEnv()),
)
```
- Policy: approve or deny tool calls before they run; a denial is fed back
  to the model, and tool errors likewise never kill the run
```
agent.WithApproval(func(ctx context.Context, call agent.ToolCall) (bool, error) {
        return call.Name != "delete_everything", nil
})
```
- Hooks observe model and tool calls; a compactor shrinks history when the
  context window fills
```
agent.WithHooks(agent.Hooks{OnToolStart: logToolCall})
agent.WithCompactor(100, summariseOlderTurns)
```
- Structured output and subagents
```
e := harness.RunInto(ctx, input, &out)
researchTool := agent.AsTool("research", "research a topic", childHarness)
```
- A tool is any implementation of `agent.Tool`; `agent.FuncTool` adapts a
  function. A model is any implementation of `agent.Model`; provider
  connectors are packages in this module, opt-in by import.
- MCP tools: the `agent/mcp` package, part of this module, adapts an
  mcp/client session's tools into `agent.Tool` values and can initialise a
  harness with them in one call. Import it only in projects that want MCP
  tools; see `mcp/README.md`.
- Shared memory: `agent.NewInMemoryMemory()` keeps history in one
  process, which breaks with multiple agent instances. The
  `agent/convex` package stores it in Convex instead — one line plus
  environment, with the Convex schema and functions prepped in go-lib
  and embedded for extraction (`WriteTemplate`); deploying them needs
  the project's own Convex CLI and auth. See `convex/README.md`
```
harness, e := agent.New(model,
        agent.WithMemory(agentconvex.FromEnv()), // CONVEX_URL + CONVEX_DEPLOY_KEY
)
```
  `Message.ProviderData` is optional opaque provider data (`[]byte`, base64
  in JSON), like `ToolCall.Signature` for an entire turn. The harness never
  interprets it. Custom memory must round-trip it unchanged; in-memory and
  Convex memory already do. Convex stores message JSON as a string, so its
  existing schema and template need no migration and old messages still load.
- Observability: plug an observer in and the harness emits `invoke_agent`,
  `chat` and `execute_tool` spans plus token/duration metrics, following
  the OpenTelemetry GenAI semantic conventions. The otel module's
  singleton implements `common.Observer`; without one, nothing is emitted
  and no OpenTelemetry code is imported.
  Use `agent.RedactObserver(obs)` to omit conversation IDs, tool names,
  tool call IDs and original error messages from agent spans.
```
// Endpoint and token come from OTEL_EXPORTER_OTLP_ENDPOINT and
// OTEL_EXPORTER_OTLP_TOKEN; the service name is set in code.
obs, e := otel.NewWithOptions(ctx, "",
        otel.WithServiceName("support-agent"),
)
defer obs.Shutdown(ctx)
harness, e := agent.New(model,
        agent.WithObserver(obs),
        agent.WithAgentName("support"),
        agent.WithModelProvider("anthropic"),
        agent.WithModelName("..."),
)
```
  Content capture (prompts, tool arguments/results) is off by default;
  `agent.WithCaptureContent(true)` opts in, with truncation.

- Choosing a provider: `agent/anthropic`, `agent/openai`, `agent/gemini` and
  `agent/grok` have the
  same constructor shape, `New(apiKey, model, opts...)` returning an
  `agent.Model`, so the choice is one line and the harness is identical
  either way. Import only the connector you use; the core package
  imports no provider SDK (a connector's SDK does enter this module's
  dependency graph for all agent consumers, the same trade-off as
  `agent/mcp`)
```
// Empty model = the connector's library DefaultModel; pass a model
// name in code to override. API keys come from the environment.
// either
model, e := anthropic.New("", "")
// or
model, e := openai.New("", "")
// or
model, e := gemini.New("", "")
// or
model, e := grok.New("", "")

harness, e := agent.New(model,
        agent.WithSystemPrompt("You are a support agent."),
        agent.WithTools(...),
)
```
- A backup model is optional: `agent/fallback` wraps a primary and a
  backup into one `agent.Model`. Each completion goes to the primary; when
  it fails (an overload, a rate limit, an outage), the same request goes
  to the backup. It switches per model call, so a run that already ran
  tools carries on without running them again. A cancelled context never
  falls back, and when both models fail the error holds both causes.
  Histories can mix providers: Gemini sends a placeholder thought
  signature with the first unsigned tool call of a turn — another
  provider's call, or one stored before signatures were carried — and
  Anthropic renames repeated tool-call IDs from other providers, with
  their results. `agent/openai` uses Responses for its default `gpt-6.2-sol`
  (including when named explicitly), and offers `WithResponsesAPI()`
  for compatible Responses endpoints. It replays reasoning and message
  phases from `Message.ProviderData` only for matching models, endpoint
  hosts and unedited text/tool calls; other connectors ignore that field.
  This lets a Responses primary fall back to Gemini, Anthropic or
  Chat-mode OpenAI using the same history. See [openai/README.md](openai/README.md).
```
primary, e := gemini.New("", "")
backup, e := anthropic.New("", "")
model, e := fallback.New(primary, backup,
        fallback.WithOnFallback(func(e error) { log.Error("MODEL_FALLBACK", e) }),
)
harness, e := agent.New(model, agent.WithSystemPrompt("..."))
```
  `fallback.WithShouldFallback(func(error) bool)` narrows which errors
  switch; by default every primary error does.
- Using several providers is several harnesses in one program — pick
  any subset: the first leads, the rest plug in as subagent tools. See
  `example/providers` for a runnable version
  (`-providers anthropic`, `-providers anthropic,openai`,
  `-providers anthropic,openai,gemini,grok`)
```
child, e := agent.New(openaiModel,
        agent.WithSystemPrompt("You are a research subagent."))
lead, e := agent.New(anthropicModel,
        agent.WithTools(agent.AsTool("openai_research",
                "Ask the OpenAI subagent to research a question", child)))
```
- Voice: `agent/voice` is the realtime voice layer — one
  `voice.Session` interface over speech-to-speech providers
  (`agent/openai/voice`, `agent/grok/voice`, `agent/gemini/voice`,
  same `New(apiKey, model, opts...)` shape, one-line choice) and over
  a pipeline (`voice.NewPipeline(harness, stt, tts)`: speech-to-text
  -> text harness -> text-to-speech, so any text model works for
  voice). The library owns no transport: a project feeds caller audio
  with `SendAudio`, plays `EventAudio` back, and maps its own media
  transport onto those directions, or uses `voice.Bridge` for
  frame-based transports (barge-in flush included). Audio formats
  convert at the edges (`voice.PCM16Format`, `voice.MuLawFormat`,
  `voice.ALawFormat`, `voice.Convert`), so a telephony transport can
  stay in G.711 while providers speak PCM16. Tool calls execute
  through the same `agent.Tool` values, approval policy and observer
  as the text harness. `Config.Memory` (with `SessionID`) gives a
  session history with no project wiring: realtime connectors load
  the last 20 stored turns into the instructions at Connect and save
  each final transcript back; the pipeline hands the store to its
  harness, which loads/saves the full history per turn. Config
  fields set at Connect override the pipeline harness for that
  session (instructions, tools, approval, memory, observer) —
  nothing set is ignored. See `example/voice`
  (`-provider openai`, `-provider grok`, `-provider gemini`)
```
client, e := openaivoice.New("", "") // agent/openai/voice, DefaultModel
// or grokvoice.New("", "")          // agent/grok/voice
// or geminivoice.New("", "")        // agent/gemini/voice
session, e := client.Connect(ctx, voice.Config{
        Instructions: "You are a support agent.",
        Voice:        "marin",
        Tools:        tools,
        Memory:       agentconvex.FromEnv(), // optional, needs SessionID
        SessionID:    threadID,
        InputFormat:  voice.MuLawFormat(), // telephony in
        OutputFormat: voice.MuLawFormat(), // telephony out
})
e = voice.Bridge(ctx, media, session, voice.MuLawFormat())
```
- Text: `agent/text` is the messaging layer — one `text.Session`
  interface over text channels (SMS, RCS, iMessage), mirroring
  voice. The library owns no transport or provider connector: a
  project implements `text.Channel` over its own transport (for
  example a REST client to a messaging gateway) and `text.Bridge`
  pumps messages between channel and session. For a gateway
  serving many senders on one channel, `text.Route` keeps one
  session per sender (keyed by `Metadata["sender"]` by default),
  connecting it on the sender's first message, with optional idle
  timeout and session bound; replies carry the inbound metadata,
  so each reaches its own sender. Pipeline mode
  (`text.NewPipeline(harness)`) runs each inbound message through
  the harness, so any text model works; `text.Config` fields set at
  Connect (instructions, tools, approval, memory, observer)
  override the harness for that session, unset fields keep the
  harness's. Built-in channels: stdin/stdout and a REST gateway
  (webhook in, POST out). `text.WithObserver(obs)` on the REST
  channel observes each reply send like the http client (client
  span, `http.client.request.duration`, trace context injected to
  the gateway); pass the same observer in `text.Config` so the
  send joins the turn's trace under the session's `invoke_agent`
  span. Without an observer, sends are unchanged. Every REST send
  carries an `Idempotency-Key` header —
  `Metadata["idempotency_key"]` if the app sets it, else
  `Message.ID`, else a new random key — so a gateway that honours
  it never delivers one send twice. See `text/example`.

### Grouping quick inbound texts

```go
channel, err := text.NewRESTChannel("", "", text.WithQuietPeriod(time.Second))
// Check err, mount channel.WebhookHandler(), then pass channel to Route or Bridge.
```

Set the quiet period once at setup. Unset or zero preserves immediate delivery,
including commands; negative durations are rejected. Enabled grouping treats
commands as ordinary text. Construction starts no background work. The first
`ReadMessage` context owns the grouping reader and timers; cancel it when done.
Each channel has independent state. Later read contexts only cancel their wait.

Custom channels can use `NewBurstChannel(ctx, channel, BurstConfig{QuietPeriod:
time.Second})`; the underlying channel must unblock reads on cancellation.
Wrapping an already grouped channel returns it unchanged, avoiding double grouping.
This adds no sessions or per-sender handlers. Each nonblank text restarts its
key's quiet period; blank keys/texts are ignored. Keys default to
`Metadata["sender"]`; custom wrappers can set `Key` to match a custom Route key.
No numeric-sender filtering is applied. Nonempty message IDs are deduplicated
across all keys: after 5000 remembered IDs, the oldest 2500 are evicted when
another ID arrives. Empty IDs are never deduplicated; memory is process-local.

`EventTime` extracts event timestamps; absent/zero timestamps use `Now`
(default `time.Now`). Groups sort stably by timestamp and join original text
with newlines. The latest event-time message supplies ID and a copied metadata
map, with arrival order breaking ties. No constituent-event list or reply
permission is synthesized. Writes pass through unchanged, including errors.
`AfterFunc` permits deterministic scheduling in tests; it must schedule callbacks
asynchronously and return a cancellation function.

EOF immediately flushes pending groups in lexical key order, then returns EOF
after queued turns drain. Other read errors discard undelivered groups and are
returned unchanged. Lifecycle cancellation discards undelivered groups and
returns its context error; already-dispatched turns are owned by Route/Bridge.
With a custom wrapper, cancelling a ReadMessage context only cancels that wait. A busy sender's timer
does not delay another sender; queued output and pending text have no size bound.
