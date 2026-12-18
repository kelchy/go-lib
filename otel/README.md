# OpenTelemetry Singleton
One client owns the tracer and meter providers and the OTLP/HTTP exporter
for a service, and plugs into the observable interfaces go-lib packages
expose (`common.Observer`) through their `WithObserver` options. Packages
default to a no-op observer, so projects that do not construct this
singleton import no OpenTelemetry at all.

Logging uses uppercase `OTEL_*` scopes through the log module.

## Usage
```
      import (
              "github.com/kelchy/go-lib/otel"
      )
```
- Initialise once with the collector base endpoint; the same endpoint and
  options return the same singleton, different credentials never share one
```
// OTEL_EXPORTER_OTLP_ENDPOINT and OTEL_EXPORTER_OTLP_TOKEN (the
// base64 credential only) come from the environment; the service
// name is set in code.
obs, e := otel.NewWithOptions(ctx, "",
        otel.WithServiceName("support-agent"),
)
defer obs.Shutdown(ctx)
```
- An empty endpoint falls back to `OTEL_EXPORTER_OTLP_ENDPOINT`, and
  `OTEL_EXPORTER_OTLP_TOKEN` (base64 credential only, no scheme) is
  sent as the `Authorization: Basic` header. The standard
  `OTEL_SERVICE_NAME` and `OTEL_EXPORTER_OTLP_HEADERS` fallbacks also
  work, and `WithHeaders` merges over both. Traces go to
  `<endpoint>/v1/traces`, metrics to `<endpoint>/v1/metrics`.
- Plug it into packages that accept an observer
```
harness, e := agent.New(model, agent.WithObserver(obs), ...)
```
- Or use it directly; it implements `common.Observer`
```
ctx, span := obs.Start(ctx, "chat model",
        common.StringAttr(common.SpanKindAttr, "client"),
        common.StringAttr("gen_ai.operation.name", "chat"),
)
defer span.End()
obs.Histogram(ctx, "gen_ai.client.token.usage", 128,
        common.StringAttr("gen_ai.token.type", "input"))
```
- `Tracer(name)` / `Meter(name)` expose the providers for code that wants
  the OpenTelemetry API directly. `WithGlobal()` also installs them as the
  OpenTelemetry globals for third-party instrumentation.
- `Shutdown` flushes, stops the providers and clears the singleton cache;
  call it on exit.
