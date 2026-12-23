# common

Shared, dependency-free contracts used across go-lib modules, so core
packages can accept cross-cutting hooks without importing an
implementation.

```bash
go get github.com/kelchy/go-lib/common
```

## Observer

`common.Observer` is the observability interface go-lib packages accept
(agent, http/server, http/client, cache, agent/text). It is opt-in and
nil by default: skip it and your build imports no OpenTelemetry. The
[`otel`](../otel/README.md) module's singleton implements it.

```go
router.SetObserver(obs) // obs from otel.NewWithOptions, or nil
```

Optional capabilities are separate interfaces an observer may also
implement — `CounterObserver` for counters and `StatusSpan` for span
status — with `AddCounter` / `SetSpanStatus` helpers that no-op when the
observer does not support them. `NoopObserver` / `NoopSpan` are provided
for tests and explicit opt-out. Attributes are built with `StringAttr`,
`IntAttr`, `BoolAttr` and `FloatAttr`.

## Helpers

- `Guard[T](guard, fn)` — run `fn` only when `guard` succeeds.
- `SliceHasString(slice, s)` — membership test for string slices.
