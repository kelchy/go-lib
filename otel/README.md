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
obs, e := otel.NewWithOptions(ctx, "https://otlp-gateway-prod-xxx.grafana.net/otlp",
        otel.WithServiceName("support-agent"),
        otel.WithHeaders(map[string]string{
                "Authorization": "Basic " + base64(instanceID + ":" + token),
        }),
)
defer obs.Shutdown(ctx)
```
- Empty endpoint, service name and headers fall back to
  `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_SERVICE_NAME` and
  `OTEL_EXPORTER_OTLP_HEADERS`. Traces go to `<endpoint>/v1/traces`,
  metrics to `<endpoint>/v1/metrics`.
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
