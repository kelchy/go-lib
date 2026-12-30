```
	// initialize with empty cors setting
        rtr := server.New([]string{})

	// sample custom middleware
        rtr.Use(func (next http.Handler) http.Handler {
                return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
                        next.ServeHTTP(w, r)
                })
        })

	// use "esc" to create a "codified" version of static files and declare like this
	// https://github.com/mjibson/esc
	// for example ~/go/bin/esc -o testdir/test.go -pkg static -ignore=".*.go" testdir
        rtr.StaticFs("/test/", static.FS(false))

	// api definition
        rtr.Get("/welcome", func(w http.ResponseWriter, r *http.Request) {
                server.JSON(w, r, map[string]string{
                        "status": "success",
                })
        })

	// run server with cleartext http/2
        rtr.Run("h2c", ":8080")
```

### Middleware before the built-ins

Use `Options.OuterMiddlewares` to prepare request context before observation
starts, or set response headers before CORS. Entries run in order, first outermost,
on every request, including CORS preflight, 404 and 405. Nil or empty keeps the
existing behavior. A nil entry returns a constructor error naming its zero-based
index. Ordinary middleware still belongs in `rtr.Engine.Use`.

These middlewares run outside this package's recovery. A panic in one is not
logged or turned into a 500 by this package. In a `net/http` listener, before any
response is written, an ordinary panic closes the HTTP/1.1 connection or resets
the HTTP/2 stream with `INTERNAL_ERROR`, and `net/http` logs it. Panicking with
`http.ErrAbortHandler` has the same connection/stream behavior without that log.
A panic from an inner handler is already recovered by the built-in middleware.

`ClientIP` is not available yet. Changing `RemoteAddr` or forwarding headers here
affects the resolved client IP and trace-source trust; do not make those changes
from untrusted input. If a middleware answers without calling `next`, the
built-ins do not run: no CORS headers, request log or span.

A span already in the context passed to `next` becomes the request span's parent,
unless the observer's extraction of trusted incoming trace headers replaces it.
`startSpan` performs that extraction before starting the span. Dropped incoming
headers leave the supplied context intact (see Observability below).

```go
package main

import (
    "context"
    "log"
    "net/http"

    "github.com/kelchy/go-lib/http/server"
)

type requestIDKey struct{}

func main() {
    rtr, err := server.NewWithOptions(&server.Options{
        OuterMiddlewares: []func(http.Handler) http.Handler{
            func(next http.Handler) http.Handler {
                return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
                    ctx := context.WithValue(r.Context(), requestIDKey{}, r.Header.Get("X-Request-ID"))
                    w.Header().Set("X-Service", "api")
                    next.ServeHTTP(w, r.WithContext(ctx))
                })
            },
        },
    })
    if err != nil {
        log.Fatal(err)
    }
    rtr.Get("/welcome", func(w http.ResponseWriter, r *http.Request) {
        requestID, _ := r.Context().Value(requestIDKey{}).(string)
        server.JSON(w, r, map[string]string{"request_id": requestID})
    })
    if err := rtr.RunContext(context.Background(), "http", ":8080"); err != nil {
        log.Fatal(err)
    }
}
```

### Graceful shutdown

`Run` and `RunS` stop on SIGINT or SIGTERM and shut down gracefully: in-flight requests get up
to 10 seconds to finish, and the call returns nil. Use `RunContext` / `RunSContext` to stop on
your own context instead.

After the shutdown timeout, remaining requests are cancelled and their connections are
closed. The server does not wait for handlers to return; a handler that ignores its
request context can still be running. Handlers should respect the request context.

Hijacked connections, such as websockets, are not closed or waited for. Their request
contexts are cancelled after a shutdown timeout, but remain unchanged after a clean
shutdown. The handler owns closing these connections.

```
	// on stop, report draining, wait 5s for the load balancer to stop sending, then give
	// in-flight requests up to 20s
	rtr.SetShutdown(20*time.Second, 5*time.Second)

	rtr.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if rtr.Draining() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	rtr.Run("http", ":8080")
```

### Timeouts

Every server gets connection timeouts by default (`DefaultTimeouts`): 5s to read the request
headers, 10s to read the request, 10s to write the response and 60s for idle keep-alive
connections. Change them with `SetTimeouts`, for example for a streaming endpoint; a 0 field
means no timeout.

```
	rtr.SetTimeouts(server.Timeouts{ReadHeader: 5 * time.Second, Read: 10 * time.Second, Write: 2 * time.Minute, Idle: 60 * time.Second})
```

### Observability

Opt-in, like the agent harness: plug the `otel` singleton (or any
`common.Observer`) in with `SetObserver` and every request emits a server
span (named by method, with `http.route`, `http.response.status_code` and
error status on 5xx/panics) plus an `http.server.request.duration`
histogram in seconds. Headers, query strings and bodies are never
recorded, and log-skip paths (`/` by default) are not observed. Without
an observer nothing is emitted and no OpenTelemetry dependency is
imported.

Incoming `traceparent`/`tracestate`/`baggage` headers are trusted only
from internal sources by default: loopback and private addresses
(RFC 1918, IPv6 unique-local; link-local is not trusted). Your own
services calling over the private network keep their distributed traces
joined up with no configuration. From any other source the headers are
dropped, the request starts a new root span (unless the request context
already holds a span) and the sampler applies its own ratio, so a public
client cannot force sampling or choose the trace ID. Note the change in
v0.5.0: before it, incoming trace context was continued from everyone.

The source checked is the resolved client IP (see Client IP below): the
TCP peer, or the `X-Forwarded-For` client when the peer is declared in
`TrustedProxies`. Behind a load balancer or ingress you must declare it,
or the check sees the proxy's private address and trusts every client
behind it. Declare the proxy range narrowly: a client address inside
that range is treated as another proxy hop, stays unresolved and is
dropped (fail-closed). `X-Forwarded-For` from an undeclared peer is
never read, so a direct client cannot spoof an internal source:

```go
obs, _ := otel.New("") // OTEL_EXPORTER_OTLP_ENDPOINT
defer obs.Shutdown(context.Background())

// no trace option needed: internal callers are trusted, public
// clients have their trace context dropped. TrustedProxies declares
// the load balancer in front, so the check sees the real client
rtr, _ := server.NewWithOptions(&server.Options{
	TrustedProxies: []string{"10.0.0.0/8"}, // your load balancer / ingress range
})
rtr.SetObserver(obs)
rtr.Get("/welcome", welcome)
rtr.Run("http", ":8080")
```

Developers can override the trusted sources with `TrustedTraceSources`
(CIDR prefixes or single IPs; an invalid entry is a constructor error):
an empty slice drops trace context from everyone, a custom list trusts
only those sources, and trusting everyone is possible but dangerous on a
public listener:

```go
// drop incoming trace context from everyone
dropAll, _ := server.NewWithOptions(&server.Options{
	TrustedTraceSources: []string{},
})

// trust only one partner network, not even private addresses
partner, _ := server.NewWithOptions(&server.Options{
	TrustedTraceSources: []string{"203.0.113.0/24"},
})

// trust everyone: any client can force sampling and choose the
// trace ID. Never on a public listener
trustAll, _ := server.NewWithOptions(&server.Options{
	TrustedTraceSources: []string{"0.0.0.0/0", "::/0"},
})
```

The caller side needs no trust option: an `http/client` with the same
observer injects `traceparent` into outgoing requests, and a server
that trusts the caller's source continues that trace:

```go
c, _ := client.New()
c.SetObserver(obs) // same otel singleton as the server
res := c.Get(ctx, "http://orders.internal:8080/welcome", nil, nil)
```

### Client IP

`server.ClientIP(r)` returns the client IP. By default it is the TCP peer
address (`RemoteAddr`) only: forwarded headers such as `X-Forwarded-For` and
`X-Real-IP` are never trusted, so a client cannot spoof its IP, and behind a
reverse proxy the value is the proxy's IP.

Behind reverse proxies you control, declare them at construction and
`X-Forwarded-For` is read — but only on requests whose TCP peer is a declared
proxy, walking the chain right-to-left past trusted hops. A client reaching
the server directly still cannot spoof: its `X-Forwarded-For` is ignored and
its peer address is the client IP. Each entry is a CIDR prefix or a single IP;
an invalid entry is a constructor error. A trusted proxy that sends no
`X-Forwarded-For` yields an empty client IP (fail-closed).

```
        rtr, err := server.NewWithOptions(&server.Options{
                TrustedProxies: []string{"10.0.0.0/8", "127.0.0.1"},
        })
```
