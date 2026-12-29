# Convex Wrapper
- https://www.convex.dev
- https://docs.convex.dev/http-api

Convex has no first-party Go client and no generic collection CRUD API:
data is read and written by calling deployed query, mutation and action
functions over HTTP. This module wraps that API with the same shape as the
mongo module — one singleton client constructed from a URI, reused for every
call, with errors logged under uppercase scopes (`CONVEX_QUERY`,
`CONVEX_MUTATION`, `CONVEX_ACTION`, `CONVEX_FUNCTION`) through the log
module. Function application errors are returned as `*convex.Error` but not
error-logged, like `mongo.ErrNoDocuments`; transport and protocol failures
are logged. Function `logLines` are emitted through the logger.

## Usage
```
      import (
              "github.com/kelchy/go-lib/convex"
      )
```
- Initialization - for simplicity this example shows getting from env. but developer can opt to use config manager.
  `New` returns the singleton for the URI: repeated calls with the same URI
  and options return the same client. It pings the deployment on first use.
```
uri := os.Getenv("CONVEX_URL") // https://<deployment>.convex.cloud
Convex, e := convex.New(uri)
```
- With auth: a user JWT, or an admin/deploy key (can call internal functions)
```
Convex, e := convex.NewWithOptions(ctx, uri, convex.WithAuth(jwt))
Convex, e := convex.NewWithOptions(ctx, uri, convex.WithAdminAuth(deployKey, nil))
```
  Different auth options give different singletons, so credentials are never
  silently shared. `SetAuth` / `SetAdminAuth` / `ClearAuth` change auth on
  the shared client and affect every holder of it.
- Query, typed with QueryInto
```
        var messages []Message
        e := Convex.QueryInto(ctx, "messages:list", convex.Args{"channel": "general"}, &messages)
```
- Mutation (serialised on the client by default, like the JS HTTP client;
  pass `convex.MutationOptions{SkipQueue: true}` to run in parallel)
```
        id, e := Convex.Mutation(ctx, "messages:send", convex.Args{"body": "hello"})
```
- Action and unknown-type function (optionally inside a component)
```
        result, e := Convex.Action(ctx, "actions:sendEmail", convex.Args{"to": "user@example.com"})
        result, e := Convex.Function(ctx, "", "messages:list", nil)
```
- Values: plain Go integers encode as Convex numbers (float64). Use
  `convex.Int64` for `v.int64()` and `convex.Bytes` (or `[]byte` in Args)
  for `v.bytes()`. Results decode numbers to float64, int64 to
  `convex.Int64`, bytes to `convex.Bytes`, objects to
  `map[string]interface{}` and arrays to `[]interface{}`.
- Observability (opt-in): pass `convex.WithObserver(observer)` at
  construction, or `Convex.SetObserver(observer)` later, where observer is
  a `common.Observer` (the otel module's singleton implements it). Every
  query/mutation/action/function call (including the `Into` forms) gets a
  client span (`convex.query`, `convex.mutation`, `convex.action`,
  `convex.function`) with the function path, component path when set,
  `server.address` (host only) and `convex.result` (`ok`, or the error
  kind: closed, invalid, transport, http, protocol, function, canceled),
  plus a `convex.call.duration` histogram in seconds by kind and outcome.
  A mutation span starts before the serialisation queue, so its duration
  includes the wait and a caller cancelled while queued is recorded as
  `canceled`; application errors thrown by a function count as failures
  with result `function`, which dashboards can filter on. Args, results,
  auth tokens/admin keys and `actingAs` are never recorded. Nil (the
  default) emits nothing and pulls in no OpenTelemetry dependency. An
  observer implementing `Inject(context.Context, http.Header)` also
  propagates trace context to the deployment. `SetObserver` affects every
  holder of the shared singleton, and the singleton cache key still names
  the observer passed at construction, so a later `NewWithOptions` with
  that original observer returns the same client reporting to the new
  observer.
```
Convex, e := convex.NewWithOptions(ctx, uri, convex.WithObserver(otelClient))
```
- Health and shutdown. Closing a shared singleton affects every holder; a
  later `New` creates a fresh client.
```
        e := Convex.Ready(ctx)
        e = Convex.Close(ctx)
```

- Live subscriptions (opt-in): `Subscribe` opens one shared WebSocket sync
  connection, lazily on first use, and pushes the latest query result
  whenever it changes. Nothing changes unless `Subscribe` is called; HTTP
  calls are unaffected. Constrain delivery with query args — the server
  only re-runs and pushes a query when a write overlaps what that query
  read, so other subscribers are not notified:
```
        sub, e := Convex.Subscribe(ctx, "inbox:pending", convex.Args{"ownerId": "owner-1"})
        defer sub.Close()
        for update := range sub.Updates() {
                if update.Err != nil { /* query function failed */ }
                // update.Value is the latest result snapshot
        }
```
  For a session owner waiting on incoming messages, subscribe once per
  owner and claim each pending row by mutation; the claim write re-runs
  the query, so the next snapshot no longer contains the claimed row:
```
        for update := range sub.Updates() {
                var pending []struct{ ID string `json:"_id"` }
                if err := update.Decode(&pending); err != nil { continue }
                for _, row := range pending {
                        _, _ = Convex.Mutation(ctx, "inbox:claim", convex.Args{"id": row.ID})
                }
        }
```
  `SubscribeInto[T]` decodes each snapshot into `T`. Semantics are
  latest-value snapshots, not an event stream: intermediate results may
  coalesce, so model work as rows a query returns (for example pending
  inbox rows claimed by mutation), not as events that must each be seen.
  Identical path+args subscriptions share one server query; the socket
  reconnects with backoff and resubscribes; ending the `Subscribe` context,
  `Subscription.Close`, or `Client.Close` unsubscribes. A fatal or auth
  error from the server is delivered as an update with `Err` set before
  the socket reconnects, so a bad key is visible in-band.
  Caveat: subscriptions speak Convex's sync WebSocket protocol
  (`/api/<clientVersion>/sync`), which is not a documented public API. The
  client version is pinned in code and covered by fake-server tests, but
  protocol drift is a maintenance cost to accept before depending on it.
