package client

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMaxResponseSize(t *testing.T) {
	for _, isJSON := range []bool{false, true} {
		body := "<p>hello</p>"
		if isJSON {
			body = `{"ok":true}`
		}
		for _, transport := range []string{"plain", "chunked", "gzip"} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Test", "preserved")
				if transport == "gzip" {
					w.Header().Set("Content-Encoding", "gzip")
					writer := gzip.NewWriter(w)
					_, _ = io.WriteString(writer, body)
					_ = writer.Close()
					return
				}
				if transport == "chunked" {
					w.(http.Flusher).Flush()
				}
				_, _ = io.WriteString(w, body)
			}))
			for _, limit := range []int64{-2, -1, 0, int64(len(body) - 1), int64(len(body)), int64(len(body) + 1), math.MaxInt64} {
				for _, limited := range []bool{false, true} {
					t.Run(fmt.Sprintf("json=%t/%s/limit=%d/rate=%t", isJSON, transport, limit, limited), func(t *testing.T) {
						c := testClient(t, nil)
						c.SetJSON(isJSON)
						var get func(context.Context, string, []byte, map[string]string) Res
						if limited {
							rc, err := NewRateLimited(1000, 10)
							if err != nil {
								t.Fatal(err)
							}
							rc.SetJSON(isJSON)
							rc.SetMaxResponseSize(limit)
							get = rc.Get
						} else {
							// -2 covers the unset default, independently of the setter.
							if limit != -2 {
								c.SetMaxResponseSize(limit)
							}
							get = c.Get
						}
						res := get(context.Background(), server.URL, nil, nil)
						if res.Response.StatusCode != 200 || res.Response.Header.Get("X-Test") != "preserved" {
							t.Fatalf("response metadata lost: %+v", res.Response)
						}
						if transport == "chunked" && res.Response.ContentLength != -1 {
							t.Fatal("expected chunked response without Content-Length")
						}
						if limit > 0 && limit < int64(len(body)) {
							if !errors.Is(res.Error, ErrResponseTooLarge) || res.HTML != "" || res.JSON != nil {
								t.Fatalf("expected size error with no partial content: %+v", res)
							}
						} else if res.Error != nil || (isJSON && string(res.JSON) != body) || (!isJSON && res.HTML != body) {
							t.Fatalf("unexpected response: %+v", res)
						}
					})
				}
			}
			server.Close()
		}
	}
}

func TestMaxResponseSizeTrailingJSONAndStatus(t *testing.T) {
	for _, status := range []int{200, 500} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{}`+strings.Repeat("x", 100))
		}))
		for _, limit := range []int64{0, 2, 3, 102} {
			observer := &plainObserver{}
			c := testClient(t, observer)
			c.SetMaxResponseSize(limit)
			res := c.Get(context.Background(), server.URL, nil, nil)
			if res.Response.StatusCode != status {
				t.Fatal("status lost")
			}
			if limit == 2 || limit == 3 {
				if !errors.Is(res.Error, ErrResponseTooLarge) || res.JSON != nil || res.HTML != "" {
					t.Fatalf("oversized trailing data: %+v", res)
				}
			} else if res.Error != nil || string(res.JSON) != `{}` {
				t.Fatalf("first JSON value should succeed: %+v", res)
			}
			if observer.spans[0].err != nil {
				t.Fatal("parse errors must retain existing span handling")
			}
		}
		server.Close()
	}
}

type trackedBody struct {
	reader io.Reader
	read   int
	closed bool
}

func (b *trackedBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.read += n
	return n, err
}

func (b *trackedBody) Close() error { b.closed = true; return nil }

func TestLimitedBodyReadAndClose(t *testing.T) {
	for _, isJSON := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			reader io.Reader
			limit  int64
			want   error
		}{
			{"oversize", strings.NewReader(strings.Repeat("x", 100)), 4, ErrResponseTooLarge},
			{"read error", &errorReader{}, 4, errors.New("read error")},
			{"probe error", io.MultiReader(strings.NewReader("null"), &errorReader{}), 4, errors.New("read error")},
			{"exact", strings.NewReader("null"), 4, nil},
			{"under", strings.NewReader("null"), 5, nil},
			{"empty", strings.NewReader(""), 5, nil},
			{"syntax", strings.NewReader("!"), 5, nil},
		} {
			t.Run(fmt.Sprintf("json=%t/%s", isJSON, tc.name), func(t *testing.T) {
				body := &trackedBody{reader: tc.reader}
				r := Res{Response: http.Response{Body: body}}
				r.parseLimited(tc.limit, isJSON)
				if !body.closed || int64(body.read) > tc.limit+1 {
					t.Fatalf("closed=%t read=%d", body.closed, body.read)
				}
				if tc.want != nil {
					if r.Error == nil || r.Error.Error() != tc.want.Error() || r.HTML != "" || r.JSON != nil {
						t.Fatalf("expected %v, got %+v", tc.want, r)
					}
				} else if isJSON && (tc.name == "empty" || tc.name == "syntax") {
					if r.Error == nil || errors.Is(r.Error, ErrResponseTooLarge) {
						t.Fatalf("expected JSON parse error: %+v", r)
					}
				} else if r.Error != nil {
					t.Fatal(r.Error)
				}
			})
		}
	}
}

func TestCallerConstructedRes(t *testing.T) {
	for _, isJSON := range []bool{false, true} {
		body := &trackedBody{reader: strings.NewReader(`{} trailing`)}
		res := Res{Response: http.Response{Body: body}}
		if isJSON {
			res.JSONparse()
			if string(res.JSON) != `{}` {
				t.Fatal(string(res.JSON))
			}
		} else {
			res.HTMLparse()
			if res.HTML != `{} trailing` {
				t.Fatal(res.HTML)
			}
		}
		if res.Error != nil || !body.closed {
			t.Fatalf("unexpected response: %+v", res)
		}
	}
}

func TestClientRequestPaths(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request", r.Header.Get("X-Request"))
		_, _ = io.WriteString(w, `{}`)
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetHTTP1(true)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()
	c, err := NewHTTP2()
	if err != nil {
		t.Fatal(err)
	}
	c.SetLogger("invalid")
	c.SetJSON(true)
	c.SetMaxResponseSize(2)
	var defaultContext context.Context // Exercise the client's nil-context timeout path.
	res := c.Get(defaultContext, server.URL, nil, map[string]string{"X-Request": "test"})
	if res.Error != nil || res.Response.Header.Get("X-Request") != "test" {
		t.Fatalf("%+v", res)
	}
	c.SetMaxResponseSize(0)
	c.SetJSON(false)
	res = c.Get(context.Background(), server.URL, nil, nil)
	if res.Error != nil || res.HTML != `{}` {
		t.Fatalf("%+v", res)
	}
	rc, err := NewRateLimited(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, call := range []func(context.Context, string, []byte, map[string]string) Res{rc.Post, rc.Put, rc.Patch, rc.Delete} {
		if res := call(ctx, server.URL, nil, nil); !errors.Is(res.Error, context.Canceled) {
			t.Fatal(res.Error)
		}
	}
}
