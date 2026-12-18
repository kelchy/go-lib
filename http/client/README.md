```
	c, _ := client.New()
	r := c.Get("https://www.google.com", nil, nil, 0)
	fmt.Println("SAMPLE HTML HEADER", r.Response)
	html, _ := r.Html()
	fmt.Println("SAMPLE HTML FIRST 64 CHARS", html[:64])
```

## Observability (opt-in)

`SetObserver` plugs in a `common.Observer` — the otel module's singleton
implements it. Nil (the default) emits nothing, and importing this package
never pulls in OpenTelemetry:

```go
c, _ := client.New()
c.SetObserver(otelClient)
```

Each request then gets a client span named by method (scheme and host
recorded; headers, query strings, bodies and URL paths never are), an
`http.client.request.duration` histogram in seconds, and trace context
propagated downstream so server spans parent to the client span.
