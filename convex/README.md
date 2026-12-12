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
- Health and shutdown. Closing a shared singleton affects every holder; a
  later `New` creates a fresh client.
```
        e := Convex.Ready(ctx)
        e = Convex.Close(ctx)
```

Queries are not reactive over HTTP; for live subscriptions use a Convex
client with a WebSocket sync engine in the frontend.
