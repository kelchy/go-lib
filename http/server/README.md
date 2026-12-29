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

### Graceful shutdown

`Run` and `RunS` stop on SIGINT or SIGTERM and shut down gracefully: in-flight requests get up
to 10 seconds to finish, and the call returns nil. Use `RunContext` / `RunSContext` to stop on
your own context instead.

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
histogram in seconds. Incoming `traceparent`/`tracestate`/`baggage`
headers are dropped by default: each request starts a new root span
(unless the request context already holds a span) and the sampler
applies its own ratio, so a client cannot force sampling or choose the
trace ID. That is the safe default for a public listener. Only on a
listener whose callers are your own services — an internal port, never
a public one — set `TrustIncomingTraceContext` at construction to
continue the caller's trace and keep distributed traces joined up.
Note the change in v0.5.0: incoming trace context is no longer
continued unless opted in, so a service whose in-cluster callers send
`traceparent` sees its traces split until it sets the option. Headers,
query strings and bodies are never recorded, and log-skip paths (`/` by
default) are not observed. Without an observer nothing is emitted and
no OpenTelemetry dependency is imported.

Trust is per listener, not a list of named services: there is no
allowlist to add a service to. A service is trusted by reaching the
internal listener, so keep that port reachable only by your own
services (cluster-internal, off the load balancer) and serve public
traffic from a separate router that leaves the option off:

```go
obs, _ := otel.New("") // OTEL_EXPORTER_OTLP_ENDPOINT
defer obs.Shutdown(context.Background())

// public listener: option omitted, incoming trace context dropped
public, _ := server.NewWithOptions(&server.Options{})
public.SetObserver(obs)
public.Get("/welcome", welcome)
go public.Run("http", ":8080")

// internal listener: only your own services can reach :8081, so
// trust their trace context and keep distributed traces joined up
internal, _ := server.NewWithOptions(&server.Options{
	TrustIncomingTraceContext: true,
})
internal.SetObserver(obs)
internal.Get("/internal/welcome", welcome)
internal.Run("http", ":8081")
```

The caller side needs no trust option: an `http/client` with the same
observer injects `traceparent` into outgoing requests, and the
internal listener above continues that trace:

```go
c, _ := client.New()
c.SetObserver(obs) // same otel singleton as the server
res := c.Get(ctx, "http://orders.internal:8081/internal/welcome", nil, nil)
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
