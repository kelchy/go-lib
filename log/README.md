# log

Scoped structured logging used across go-lib. Plain or JSON output,
selected per logger; debug lines are suppressed when
`GO_ENV=production`.

```bash
go get github.com/kelchy/go-lib/log
```

```go
import Log "github.com/kelchy/go-lib/log"

logger, err := Log.New("standard") // "standard", "erroronly" or "empty"
if err != nil {
	log.Fatal(err)
}
logger.Out("myservice", "started")
logger.Error("myservice", err)
logger.JSONDisable() // plain text instead of JSON
```

`NewExtended` adds per-line context (trace ID, user ID, tenant):

```go
logger, _ := Log.NewExtended("standard")
ctx := Log.ContextData{TraceID: "trace123", UserID: "user456", Tenant: "tenantABC"}
logger.Info("myservice", ctx, "some data", "a message")
```

See [`example/log_example.go`](example/log_example.go) for a runnable
example.
