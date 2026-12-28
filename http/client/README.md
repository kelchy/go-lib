```
	c, _ := client.New()
	r := c.Get("https://www.google.com", nil, nil, 0)
	fmt.Println("SAMPLE HTML HEADER", r.Response)
	html, _ := r.Html()
	fmt.Println("SAMPLE HTML FIRST 64 CHARS", html[:64])
```

## HTTP/2 transport

`NewHTTP2` and `NewRateLimitedHTTP2` use `*http.Transport` rather than
`*http2.Transport` starting in v0.4.1. Update any concrete transport type
assertions. Both constructors still use cleartext HTTP/2 for `http://` and
`https://` URLs (no TLS handshake), ignore proxy environment variables,
and do not fall back to HTTP/1.

## Maximum response size (opt-in)

`SetMaxResponseSize(bytes int64)` is available on `Client` and
`RateLimitedClient`. Unset, zero, and negative values mean unlimited.
Positive limits count body bytes read after transparent decompression for
both JSON and HTML, including trailing data after the first JSON value.
Exactly at the limit succeeds; larger bodies return `ErrResponseTooLarge`
with no partial JSON or HTML. Status and headers remain in `Res.Response`.
At most the limit plus one body bytes are read. The exported `Res.JSONparse`
and `Res.HTMLparse` methods remain unlimited.

```go
package main

import (
	"context"
	"errors"
	"log"

	"github.com/kelchy/go-lib/http/client"
)

func main() {
	c, err := client.New()
	if err != nil {
		log.Fatal(err)
	}
	c.SetMaxResponseSize(1 << 20) // 1 MiB
	r := c.Get(context.Background(), "https://example.com/data.json", nil, nil)
	if errors.Is(r.Error, client.ErrResponseTooLarge) {
		log.Print("response exceeds 1 MiB")
	} else if r.Error != nil {
		log.Print(r.Error)
	}
}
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

Request failures in logs and spans contain only a recognized cause (such as
cancellation, timeout, DNS or TLS failure), or a fixed fallback message. They
never retain the original error or its URL text. `Res.Error` still returns the
original error unchanged, including its type, text and unwrap behavior.
