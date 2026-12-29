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
- The resource carries `service.instance.id` defaulting to the
  hostname (the pod name on Kubernetes), or a generated UUID when the
  hostname cannot be read, so replicas export separate metric series
  instead of merging into one. Override it with
  `WithResourceAttributes(map[string]interface{}{"service.instance.id": "..."})`,
  `OTEL_SERVICE_INSTANCE_ID`, or a `service.instance.id` entry in
  `OTEL_RESOURCE_ATTRIBUTES`, in that order.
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
- `Start` continues the trace in `ctx`. Use `ctx, span := obs.StartRoot(ctx, "work")`
  when the work needs its own trace ID and sampling decision. The new root
  uses the client's `WithSampleRatio` setting and keeps cancellation, deadlines
  and context values, including baggage. End the span with `defer span.End()`.
- `Histogram` picks unit and buckets by name, per the OpenTelemetry
  semantic conventions: `*.duration` histograms get unit `s` and
  second-scale buckets (`gen_ai.client.operation.duration` extends to
  81.92s), and `gen_ai.client.token.usage` gets unit `{token}` and
  token buckets. Other names keep the SDK defaults.
- `TraceContext` reads the current span without exposing OpenTelemetry types.
  Nil contexts, missing spans and invalid span contexts return `"", "", false`.
  Valid unsampled spans still return their IDs with `sampled=false`. After
  `Extract`, before `Start`, the IDs belong to the remote caller; after
  `Start`, the span ID belongs to the local span. IDs are lowercase hex.
- Check `otel.IsRecording(ctx)` before computing expensive span attributes.
  A sampled remote parent and a sampled span that has ended both return
  `false`, even though `TraceContext` still reports `sampled=true`. A nil
  context or one without a span also returns `false`.
- `Counter` implements `common.CounterObserver`, so `common.AddCounter` also
  works. Both ignore negative values and allow zero. Instruments are cached
  by name; attributes use the same conversion as `Histogram`.

```go
import (
        "context"
        "fmt"

        "github.com/kelchy/go-lib/common"
        "github.com/kelchy/go-lib/otel"
)

func recordWork(ctx context.Context, obs *otel.Client) {
        ctx, span := obs.Start(ctx, "work")
        defer span.End()
        traceID, spanID, sampled := otel.TraceContext(ctx)
        fmt.Printf("trace=%s span=%s sampled=%t\n", traceID, spanID, sampled)
        common.AddCounter(obs, ctx, "jobs.completed", 1,
                common.StringAttr("job.type", "sync"))
        // Direct calls work too; this adds another two to the same series.
        obs.Counter(ctx, "jobs.completed", 2,
                common.StringAttr("job.type", "sync"))
}
```

  With `WithPrometheus()`, this counter is exposed as `jobs_completed_total`
  (dots become underscores and `_total` is appended), with label
  `job_type="sync"`. OTLP retains the instrument name `jobs.completed`.

- `Tracer(name)` / `Meter(name)` expose the providers for code that wants
  the OpenTelemetry API directly. `WithGlobal()` also installs them as the
  OpenTelemetry globals for third-party instrumentation.
- `Shutdown` flushes, stops the providers and clears the singleton cache;
  call it on exit.
- Or expose metrics for Prometheus-style scraping instead of (or as
  well as) pushing them. `WithPrometheus()` makes the endpoint
  optional; mount the handler and a scraper such as Grafana Alloy or
  Prometheus polls it. Scraping is metrics-only — traces still push
  over OTLP to the endpoint (point it at Alloy's OTLP receiver), and
  with no endpoint spans are created but not exported. With an
  endpoint, metrics both push and scrape.
```
obs, e := otel.NewWithOptions(ctx, "",
        otel.WithServiceName("support-agent"),
        otel.WithPrometheus(),
)
router.SetObserver(obs)
router.SetLogSkipPath([]string{"/", "/metrics"})
router.Get("/metrics", obs.PrometheusHandler().ServeHTTP)
```
  The handler serves the Prometheus text exposition format (the open
  format Prometheus defined and OpenMetrics standardised) from a
  private registry, and 404s if the client was not constructed
  `WithPrometheus`, so mounting it unconditionally is safe. Only this
  module gains the Prometheus exporter dependency; core and http
  modules import neither OpenTelemetry nor Prometheus.

## Export errors

```go
var exportFailures atomic.Uint64
obs, err := otel.NewWithOptions(ctx, endpoint,
        otel.WithExportErrorHandler(func(error) {
                exportFailures.Add(1)
        }),
)
```

The example uses the standard library `sync/atomic` package. Handle `err` before using
`obs`. The handler runs synchronously once per failed or partially rejected
trace or metric export. It should return quickly and must not call `Shutdown`
or flush the same client's providers. Use `Counter` or `Histogram` in the handler.
Avoid starting spans there: each causes another export that can fail and call
the handler again. It does not cover queue-full span drops or Prometheus
scrapes. With a handler set, export errors go only to it, bypassing the
process-wide OpenTelemetry handler, which prints to stderr by default. Without
a handler, the existing process-wide error reporting is unchanged. Non-export
errors still go to the process-wide handler.
A failed final metric export is handled rather than returned by `Shutdown`;
exporter shutdown errors and expired context errors are still returned.

Errors can contain the endpoint URL and collector response body. Avoid
credentials in URLs and treat the text as sensitive; go-lib never adds exporter
header values to errors. A collector can still echo sensitive data in its body.
Nil preserves default behavior. Setting a handler adds only its presence to the
singleton key: for otherwise identical options, the first client's handler wins,
even if later calls supply a different function.
