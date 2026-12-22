# Monitoring

Define a dashboard and its alerts once in Go. Preview the requests offline
or publish them from a release job. The Grafana adapter works with existing
Prometheus metrics, including metrics collected from [go-lib/otel](../otel/README.md).
Both packages use only the standard library.

## Install

After the first module release, run `go get github.com/kelchy/go-lib/monitoring`.

## Run the checkout example

From the repository root, run the [checkout example](example/main.go).

```sh
cd monitoring
go run ./example
```

It prints the Grafana request bodies for a checkout success chart and a paused
warning. The warning compares the last five minutes of checkouts against a
99% success target, with a two-minute delay. The example runs offline.

## Preview a dashboard

This example prints JSON for a dashboard and a paused alert. It needs no
credentials or network access. The panel and alert share the same query.

```go
package main

import (
    "encoding/json"
    "log"
    "os"
    "time"

    "github.com/kelchy/go-lib/monitoring"
    "github.com/kelchy/go-lib/monitoring/grafana"
)

func main() {
    dashboard, err := monitoring.New("orders",
        monitoring.WithTitle("Orders"),
        monitoring.WithPanel(monitoring.Panel{Title: "Orders waiting", Signal: "queue"}),
        monitoring.WithAlert(monitoring.Alert{
            ID: "orders-backlog", Name: "Orders are backing up",
            Comparison: monitoring.Above, Threshold: 100,
            Duration: 5 * time.Minute, Severity: "warning",
        }),
    )
    if err != nil {
        log.Fatal(err)
    }
    bundle, err := grafana.Render(dashboard, grafana.Target{
        FolderUID: "orders-team", PrometheusUID: "metrics",
        Queries: map[string]string{
            "queue": `sum(orders_waiting{environment="demo"})`,
        },
    })
    if err != nil {
        log.Fatal(err)
    }
    if err := json.NewEncoder(os.Stdout).Encode(bundle); err != nil {
        log.Fatal(err)
    }
}
```

The title defaults to the dashboard ID. Each `WithPanel` appends a chart.
`WithAlert` attaches one alert to the preceding panel. Use `Above` or `Below`
for strict comparisons. A zero duration fires on the first matching evaluation.
Use whole seconds and IDs of 1–40 letters, digits, hyphens or underscores.
Keep dashboard and alert IDs stable and unique in the organization.

Supply complete PromQL for each signal, scoped to the intended service and
environment. Scheduled alerts cannot rely on dashboard variable selections.
Use the names and labels visible in Prometheus after telemetry conversion.

## Publish to Grafana

Call this function from the job that owns the dashboard. Supply the Grafana
base URL and a service account token authorized to read and write dashboards
and alert rules in the destination folder. The folder and Prometheus data
source must already exist.

```go
package publisher

import (
    "context"

    "github.com/kelchy/go-lib/monitoring"
    "github.com/kelchy/go-lib/monitoring/grafana"
)

func Publish(ctx context.Context, endpoint, token string, dashboard monitoring.Dashboard, queries map[string]string) error {
    client, err := grafana.NewWithOptions(ctx, endpoint,
        grafana.WithToken(token),
        grafana.WithFolder("orders-team"),
        grafana.WithDataSource("metrics"),
        grafana.WithOwner("orders"),
    )
    if err != nil {
        return err
    }
    defer client.Shutdown(ctx)
    return client.Apply(ctx, dashboard, queries)
}
```

- `New`, `NewContext` and `NewWithOptions` share a client for the same endpoint,
  token, folder, data source and owner. Use HTTPS, or HTTP on a loopback IP
  for local tests. Requests time out after 20 seconds and reject redirects.
- `WithToken`, `WithFolder` and `WithDataSource` are required. `WithOwner`
  defaults to the folder UID. Give independent publishers distinct owner IDs
  in shared folders. Restrict access with Grafana permissions.
- In a long-running process, call `Shutdown` once when all users have finished.
  The next constructor call creates a fresh client.
- `Apply` checks ownership against the dashboard tag and alert label before
  writing. It creates missing resources, updates changed definitions and
  reads back each write. Retry after a partial failure. Matching resources
  and omitted rules receive no writes.
- New alerts start paused. Updates preserve pause state and notification
  settings. Check routing in Grafana before enabling evaluation.

## Manage one alert

| Method | Effect |
|---|---|
| `client.GetAlert(ctx, id)` | Returns the managed rule and an error. |
| `client.UpdateThreshold(ctx, id, 150)` | Changes a single above/below threshold. |
| `client.PauseAlert(ctx, id)` | Suspends evaluation. |
| `client.ResumeAlert(ctx, id)` | Enables evaluation. |

`Apply` and `UpdateThreshold` reject rules with custom recovery thresholds.
A later `Apply` restores the threshold from the definition. Update the
definition to keep a change permanently. Serialize writers for the same
resources. Grafana's alert provisioning API lacks conditional updates, so
another process can still edit a rule between the final read and the write.

## Monitor a success target

Use `monitoring.SLO` to select successful and eligible counters, a rolling
window and a target fraction such as `0.99` for 99%. `grafana.SuccessRatio`
builds the PromQL. `SLO.Alert` creates a below-target alert with the pending
duration you choose. The [example](example/main.go) uses a five-minute
window and a two-minute delay.

Zero or absent traffic yields no data. With traffic, a missing successful
subset of the same counter counts as zero. A missing separate success
counter yields no data. The service defines which events count as successes.

Run `make test-monitoring` at the repository root for lint, vet, race tests
and coverage.
