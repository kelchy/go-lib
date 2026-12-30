package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"
)

func await302[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for event")
		var zero T
		return zero
	}
}

// Exercise the public entry points with a real listener and negotiated protocol.
func TestShutdownCancellation(t *testing.T) {
	for _, proto := range []string{"http", "h2c1", "h2c2", "https1", "https2"} {
		for _, body := range []string{"read", "unread", "sending"} {
			t.Run(proto+"/"+body, func(t *testing.T) {
				rtr, _ := New(nil, nil)
				rtr.SetShutdown(30*time.Millisecond, 0)
				started := make(chan context.Context, 1)
				release := make(chan struct{})
				defer close(release)
				rtr.Post("/", func(w http.ResponseWriter, r *http.Request) {
					if body == "read" {
						_, _ = io.Copy(io.Discard, r.Body)
					}
					want := 1
					if strings.HasSuffix(proto, "2") {
						want = 2
					}
					if r.ProtoMajor != want {
						t.Errorf("protocol = %s", r.Proto)
					}
					started <- r.Context()
					<-release
				})
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				old := listen
				listen = func(string, string) (net.Listener, error) { return ln, nil }
				defer func() { listen = old }()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				scheme := "http"
				if strings.HasPrefix(proto, "https") {
					scheme = "https"
					crt, key := writeCert(t)
					go func() { done <- rtr.RunSContext(ctx, "https", ln.Addr().String(), crt, key) }()
				} else {
					p := "http"
					if strings.HasPrefix(proto, "h2c") {
						p = "h2c"
					}
					go func() { done <- rtr.RunContext(ctx, p, ln.Addr().String()) }()
				}
				protocols := new(http.Protocols)
				protocols.SetHTTP1(!strings.HasSuffix(proto, "2"))
				protocols.SetHTTP2(proto == "https2")
				protocols.SetUnencryptedHTTP2(proto == "h2c2")
				tr := &http.Transport{Protocols: protocols, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
				defer tr.CloseIdleConnections()
				var payload io.Reader = strings.NewReader("payload")
				endBody := func() {}
				if body == "sending" {
					pr, pw := io.Pipe()
					defer func() { _ = pr.Close(); _ = pw.Close() }()
					go func() { _, _ = pw.Write([]byte("partial")) }()
					endBody = func() { _ = pw.Close() }
					payload = pr
				}
				req, err := http.NewRequest(http.MethodPost, scheme+"://"+ln.Addr().String()+"/", payload)
				if err != nil {
					t.Fatal(err)
				}
				clientDone := make(chan error, 1)
				go func() {
					res, e := tr.RoundTrip(req)
					if e == nil {
						_ = res.Body.Close()
					}
					clientDone <- e
				}()
				requestCtx := await302(t, started)
				cancel()
				if err := await302(t, done); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, http.ErrServerClosed) {
					t.Fatalf("shutdown = %v", err)
				}
				select {
				case <-requestCtx.Done():
				case <-time.After(100 * time.Millisecond):
					t.Error("request context remains live after timeout")
				}
				endBody()
				if err := await302(t, clientDone); err == nil {
					t.Fatal("request connection remained open")
				}
			})
		}
	}
}

func TestShutdownDrainAndHijack(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(fmt.Sprint(timeout), func(t *testing.T) {
			rtr, _ := New(nil, nil)
			rtr.SetShutdown(50*time.Millisecond, 0)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			old := listen
			listen = func(string, string) (net.Listener, error) { return ln, nil }
			defer func() { listen = old }()
			hijacked := make(chan net.Conn, 1)
			hijackCtx := make(chan context.Context, 1)
			release := make(chan struct{})
			defer close(release)
			rtr.Get("/hijack", func(w http.ResponseWriter, r *http.Request) {
				conn, _, e := w.(http.Hijacker).Hijack()
				if e != nil {
					t.Error(e)
					return
				}
				hijacked <- conn
				hijackCtx <- r.Context()
				<-release
			})
			started := make(chan context.Context, 1)
			finish := make(chan struct{})
			rtr.Get("/active", func(w http.ResponseWriter, r *http.Request) {
				started <- r.Context()
				<-finish
				_, _ = io.WriteString(w, "full response")
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := run(rtr, ctx, "http", ln.Addr().String())
			conn, e := net.Dial("tcp", ln.Addr().String())
			if e != nil {
				t.Fatal(e)
			}
			defer func() { _ = conn.Close() }()
			_, _ = io.WriteString(conn, "GET /hijack HTTP/1.1\r\nHost: local\r\n\r\n")
			serverConn := await302(t, hijacked)
			defer func() { _ = serverConn.Close() }()
			hc := await302(t, hijackCtx)
			response := make(chan string, 1)
			go func() {
				res, e := http.Get("http://" + ln.Addr().String() + "/active")
				if e != nil {
					response <- e.Error()
					return
				}
				defer func() { _ = res.Body.Close() }()
				b, _ := io.ReadAll(res.Body)
				response <- string(b)
			}()
			active := await302(t, started)
			cancel()
			deadline := time.After(time.Second)
			for !rtr.Draining() {
				select {
				case <-deadline:
					t.Fatal("no drain")
				default:
					runtime.Gosched()
				}
			}
			select {
			case <-active.Done():
				t.Fatal("cancelled during drain")
			default:
			}
			if !timeout {
				close(finish)
				if got := await302(t, response); got != "full response" {
					t.Fatalf("response %q", got)
				}
			}
			err = await302(t, done)
			if timeout {
				close(finish)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
				await302(t, hc.Done())
			} else {
				if err != nil {
					t.Fatal(err)
				}
				select {
				case <-hc.Done():
					t.Fatal("clean shutdown cancelled hijack")
				default:
				}
			}
			// Both Shutdown and Close leave ownership of a hijacked socket to the caller.
			sent := make(chan error, 1)
			go func() { _, e := serverConn.Write([]byte("x")); sent <- e }()
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			b := make([]byte, 1)
			if _, e = io.ReadFull(conn, b); e != nil || b[0] != 'x' {
				t.Fatalf("hijack closed: %v", e)
			}
			if e = await302(t, sent); e != nil {
				t.Fatal(e)
			}
		})
	}
}

type shutdownErrorListener struct {
	net.Listener
	fail     <-chan struct{}
	err      error
	accepted bool
}

func (l *shutdownErrorListener) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true
		return l.Listener.Accept()
	}
	<-l.fail
	return nil, l.err
}

func TestShutdownJoinsServeError(t *testing.T) { testShutdownServeError(t, true) }

func TestShutdownCleanDrainServeError(t *testing.T) { testShutdownServeError(t, false) }

func testShutdownServeError(t *testing.T, timeout bool) {
	t.Helper()
	rtr, _ := New(nil, nil)
	rtr.SetShutdown(20*time.Millisecond, 100*time.Millisecond)
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	fail := make(chan struct{})
	sentinel := errors.New("serve failed")
	old := listen
	listen = func(string, string) (net.Listener, error) {
		return &shutdownErrorListener{Listener: ln, fail: fail, err: sentinel}, nil
	}
	defer func() { listen = old }()
	started := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	rtr.Get("/", func(http.ResponseWriter, *http.Request) { close(started); <-release })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := run(rtr, ctx, "http", ln.Addr().String())
	go func() {
		res, e := http.Get("http://" + ln.Addr().String())
		if e == nil {
			_ = res.Body.Close()
		}
	}()
	await302(t, started)
	cancel()
	deadline := time.After(time.Second)
	for !rtr.Draining() {
		select {
		case <-deadline:
			t.Fatal("no drain")
		default:
			runtime.Gosched()
		}
	}
	if !timeout {
		close(release)
	}
	close(fail)
	err := await302(t, done)
	if !timeout {
		if err != sentinel {
			t.Fatalf("serve error = %v, want original sentinel", err)
		}
		return
	}
	if !errors.Is(err, sentinel) || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("joined error %v", err)
	}
}

func TestShutdownImmediateStop(t *testing.T) {
	rtr, _ := New(nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := rtr.RunContext(ctx, "http", "127.0.0.1:0"); err != nil {
		t.Fatalf("immediate stop = %v, want nil", err)
	}
}
