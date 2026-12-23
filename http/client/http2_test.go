package client

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHTTP2Compatibility(t *testing.T) {
	// A broken proxy must never intercept either scheme.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	for _, scheme := range []string{"http", "https"} {
		for _, rateLimited := range []bool{false, true} {
			t.Run(scheme+"/rate="+map[bool]string{false: "false", true: "true"}[rateLimited], func(t *testing.T) {
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.ProtoMajor != 2 {
						t.Errorf("server protocol = %s", r.Proto)
					}
					w.Header().Set("X-Remote", r.RemoteAddr)
					w.Header().Set("Content-Encoding", "gzip")
					writer := gzip.NewWriter(w)
					_, _ = io.WriteString(writer, "response")
					_ = writer.Close()
				}))
				server.Config.Protocols = new(http.Protocols)
				server.Config.Protocols.SetUnencryptedHTTP2(true)
				server.Start()
				defer server.Close()
				c, err := NewHTTP2()
				if err != nil {
					t.Fatal(err)
				}
				var rc RateLimitedClient
				if rateLimited {
					rc, err = NewRateLimitedHTTP2(1000, 10)
					if err != nil {
						t.Fatal(err)
					}
					c = *rc.Client
				}
				defer c.Client.CloseIdleConnections()
				if transport, ok := c.Client.Transport.(*http.Transport); ok && transport.Proxy != nil {
					t.Fatal("proxy environment handling must remain disabled")
				}
				c.SetLogger("empty")
				c.SetJSON(false)
				get := c.Get
				if rateLimited {
					*rc.Client = c
					get = rc.Get
				}
				target := strings.Replace(server.URL, "http:", scheme+":", 1)
				var remote string
				for i := 0; i < 2; i++ {
					res := get(context.Background(), target, nil, nil)
					if res.Error != nil || res.HTML != "response" || res.Response.ProtoMajor != 2 || !res.Response.Uncompressed {
						t.Fatalf("response: %+v", res)
					}
					if i > 0 && res.Response.Header.Get("X-Remote") != remote {
						t.Fatal("connection not reused")
					}
					remote = res.Response.Header.Get("X-Remote")
				}
				if rateLimited {
					rc.SetMaxResponseSize(7)
					get = rc.Get
				} else {
					c.SetMaxResponseSize(7)
					get = c.Get
				}
				if res := get(context.Background(), target, nil, nil); !errors.Is(res.Error, ErrResponseTooLarge) || res.HTML != "" || res.Response.ProtoMajor != 2 {
					t.Fatalf("limit: %+v", res)
				}
			})
		}
	}
}

func TestHTTP2FailureAndCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "http1") }))
	defer server.Close()
	c, err := NewHTTP2()
	if err != nil {
		t.Fatal(err)
	}
	c.SetLogger("empty")
	c.SetTimeout(200)
	var defaultContext context.Context
	if res := c.Get(defaultContext, server.URL, nil, nil); res.Error == nil {
		t.Fatal("HTTP/1 fallback")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if res := c.Get(ctx, server.URL, nil, nil); !errors.Is(res.Error, context.Canceled) {
		t.Fatal(res.Error)
	}

	slow := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	slow.Config.Protocols = new(http.Protocols)
	slow.Config.Protocols.SetUnencryptedHTTP2(true)
	slow.Start()
	defer slow.Close()
	ctx, cancel = context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if res := c.Get(ctx, slow.URL, nil, nil); !errors.Is(res.Error, context.DeadlineExceeded) {
		t.Fatal(res.Error)
	}
	if res := c.Get(defaultContext, slow.URL, nil, nil); !errors.Is(res.Error, context.DeadlineExceeded) {
		t.Fatal(res.Error)
	}
	c.Client.CloseIdleConnections()

	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "unexpected TLS") }))
	defer tlsServer.Close()
	if res := c.Get(defaultContext, tlsServer.URL, nil, nil); res.Error == nil {
		t.Fatal("unexpected TLS handshake")
	}
}
