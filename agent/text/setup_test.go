package text

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRESTQuietPeriodSetup(t *testing.T) {
	if _, err := NewRESTChannel("http://gateway", "", WithQuietPeriod(-1)); err == nil {
		t.Fatal("negative duration accepted")
	}
	for _, opts := range [][]RESTOption{nil, {WithQuietPeriod(0)}} {
		ch, err := NewRESTChannel("http://gateway", "", opts...)
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{"/stop", "hello", "hello"} {
			ch.inbox <- bm("same", "", text)
			got, err := ch.ReadMessage(t.Context())
			if err != nil || got.Text != text {
				t.Fatal(got, err)
			}
		}
		if ch.reader != nil {
			t.Fatal("default starts grouping")
		}
	}
	ch, err := NewRESTChannel("http://gateway", "", WithQuietPeriod(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	timers := make(chan func(), 10)
	stopped := make(chan struct{}, 10)
	ch.burstConfig.AfterFunc = func(_ time.Duration, f func()) func() bool {
		timers <- f
		return func() bool { stopped <- struct{}{}; return true }
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan Message, 1)
	go func() { m, _ := ch.ReadMessage(ctx); result <- m }()
	handler := ch.WebhookHandler()
	// Concurrent webhook senders, with a deterministic boundary between arrivals.
	for round := 0; round < 2; round++ {
		var wg sync.WaitGroup
		for _, sender := range []string{"a", "b"} {
			wg.Go(func() {
				req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(fmt.Sprintf(`{"id":%q,"from":%q,"text":%q,"metadata":{"conversation":"protected"}}`, fmt.Sprintf("%s%d", sender, round), sender, fmt.Sprint(round))))
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				if w.Code != http.StatusAccepted {
					t.Errorf("webhook: %d", w.Code)
				}
			})
		}
		wg.Wait()
		first, second := <-timers, <-timers
		if round == 1 {
			first()
			second()
		}
	}
	got := <-result
	other, err := ch.ReadMessage(ctx)
	if err != nil || got.Text != "0\n1" || other.Text != "0\n1" || got.Metadata["sender"] == other.Metadata["sender"] || other.Metadata["conversation"] != "protected" {
		t.Fatal(got, other, err)
	}
	wrapped, err := NewBurstChannel(ctx, ch, BurstConfig{QuietPeriod: time.Second})
	if err != nil || wrapped != ch {
		t.Fatal("double grouping", err)
	}
	ch.inbox <- bm("pending", "a", "discard")
	<-timers
	cancel()
	if _, err := ch.ReadMessage(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	b := ch.reader.(*burstChannel)
	// Wait for the cancellation callback and reader to complete cleanup.
	for i := 0; i < 5; i++ {
		<-stopped
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) != 0 || len(b.ready) != 0 {
		t.Fatal("retained pending messages")
	}
}

func TestBurstNoDoubleGroupingAndMetadata(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	raw, _ := NewRESTChannel("http://gateway", "")
	wrapped, err := NewBurstChannel(ctx, raw, BurstConfig{QuietPeriod: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	again, err := NewBurstChannel(ctx, wrapped, BurstConfig{QuietPeriod: time.Second})
	if err != nil || again != wrapped {
		t.Fatal("double grouping", err)
	}
	b, timers := burstFixture()
	m := bm("1", "a", "original")
	b.accept(m)
	m.Metadata["sender"] = "mutated"
	(*timers)[0]()
	got, err := b.ReadMessage(t.Context())
	if err != nil || got.Metadata["sender"] != "a" {
		t.Fatal(got, err)
	}
}

func TestRESTQuietPeriodEntryPoint(t *testing.T) {
	for _, route := range []bool{false, true} {
		t.Run(fmt.Sprint(route), func(t *testing.T) {
			replies := make(chan string, 1)
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var out restOutbound
				if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
					t.Error(err)
				}
				replies <- out.To
				w.WriteHeader(http.StatusAccepted)
			}))
			defer gateway.Close()
			ch, err := NewRESTChannel(gateway.URL, "", WithQuietPeriod(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			timers := make(chan func(), 2)
			ch.burstConfig.AfterFunc = func(_ time.Duration, f func()) func() bool { timers <- f; return func() bool { return true } }
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			if route {
				conn := newConnector()
				go func() { done <- Route(ctx, ch, conn.connect) }()
			} else {
				s := session(t, fakeModel{})
				defer func() { _ = s.Close() }()
				go func() { done <- Bridge(ctx, ch, s) }()
			}
			inbound := httptest.NewServer(ch.WebhookHandler())
			defer inbound.Close()
			for _, text := range []string{"one", "two"} {
				resp, err := http.Post(inbound.URL, "application/json", strings.NewReader(fmt.Sprintf(`{"from":"a","text":%q}`, text)))
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusAccepted {
					t.Fatal(resp.Status)
				}
				timer := <-timers
				if text == "two" {
					timer()
				}
			}
			select {
			case to := <-replies:
				if to != "a" {
					t.Fatal(to)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing reply")
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}
