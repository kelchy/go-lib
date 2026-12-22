package text

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"
)

func burstFixture() (*burstChannel, *[]func()) {
	tasks := []func(){}
	b := &burstChannel{ctx: context.Background(), cfg: BurstConfig{QuietPeriod: time.Second, Key: func(m Message) string { return m.Metadata["sender"] }, EventTime: func(m Message) time.Time {
		if m.ID == "early" {
			return time.Unix(1, 0)
		}
		return time.Time{}
	}, Now: func() time.Time { return time.Unix(2, 0) }, AfterFunc: func(_ time.Duration, f func()) func() bool {
		tasks = append(tasks, f)
		return func() bool { return true }
	}}, pending: map[string]*burstGroup{}, seen: map[string]bool{}, changed: make(chan struct{})}
	return b, &tasks
}
func bm(id, key, text string) Message {
	return Message{ID: id, Text: text, Metadata: map[string]string{"sender": key}}
}
func TestBurstGrouping(t *testing.T) {
	b, tasks := burstFixture()
	b.accept(bm("", "", "ignored"))
	b.accept(bm("", "a", " \t"))
	b.accept(bm("late", "a", "second"))
	stale := (*tasks)[0]
	b.accept(bm("early", "a", "first"))
	b.accept(bm("early", "a", "duplicate"))
	stale()
	if len(b.ready) != 0 {
		t.Fatal("stale timer")
	}
	b.accept(bm("", "b", "other"))
	(*tasks)[2]()
	got, err := b.ReadMessage(t.Context())
	if err != nil || got.Text != "other" {
		t.Fatal(got, err)
	}
	(*tasks)[1]()
	(*tasks)[1]()
	got, err = b.ReadMessage(t.Context())
	if err != nil || got.Text != "first\nsecond" || got.ID != "late" {
		t.Fatal(got, err)
	}
	b.accept(bm("", "a", "one"))
	b.accept(bm("", "a", "two"))
	b.finish(io.EOF)
	got, err = b.ReadMessage(t.Context())
	if err != nil || got.Text != "one\ntwo" {
		t.Fatal(got, err)
	}
	if _, err = b.ReadMessage(t.Context()); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	b.accept(bm("x", "a", "ignored"))
	b.finish(errors.New("late"))
}
func TestBurstBoundAndFailure(t *testing.T) {
	b, _ := burstFixture()
	for i := 0; i < 5001; i++ {
		b.accept(bm(fmt.Sprint(i), "a", "x"))
	}
	if len(b.ids) != 2501 || b.seen["0"] {
		t.Fatal(len(b.ids))
	}
	b.accept(bm("0", "a", "replayed"))
	if !b.seen["0"] {
		t.Fatal("not evicted")
	}
	failure := errors.New("read failed")
	b.finish(failure)
	if _, err := b.ReadMessage(t.Context()); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if len(b.pending) != 0 || len(b.ready) != 0 {
		t.Fatal("pending retained")
	}
	b, _ = burstFixture()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := b.ReadMessage(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	b.ctx = ctx
	if _, err := b.ReadMessage(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
func TestBurstConstructionAndComposition(t *testing.T) {
	for _, tc := range []struct {
		ctx context.Context
		ch  Channel
		d   time.Duration
	}{{nil, &fakeChannel{}, time.Second}, {t.Context(), nil, time.Second}, {t.Context(), &fakeChannel{}, 0}, {t.Context(), &fakeChannel{}, -1}} {
		if _, err := NewBurstChannel(tc.ctx, tc.ch, BurstConfig{QuietPeriod: tc.d}); err == nil {
			t.Fatal("invalid config")
		}
	}
	for _, route := range []bool{false, true} {
		raw := &fakeChannel{in: []Message{bm("1", "a", "one"), bm("2", "a", "two"), bm("3", "b", "other")}, readErr: io.EOF}
		ctx, cancel := context.WithCancel(t.Context())
		wrapped, err := NewBurstChannel(ctx, raw, BurstConfig{QuietPeriod: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		if route {
			conn := newConnector()
			if err := Route(ctx, wrapped, conn.connect); err != nil {
				t.Fatal(err)
			}
			if len(conn.connectedKeys()) != 2 {
				t.Fatal("routing")
			}
		} else {
			s := session(t, fakeModel{})
			if err := Bridge(ctx, wrapped, s); err != nil {
				t.Fatal(err)
			}
			_ = s.Close()
		}
		cancel()
		if len(raw.out) != 2 || raw.out[0].Metadata["sender"] == "" {
			t.Fatal(raw.out)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	raw := newLiveChannel()
	wrapped, err := NewBurstChannel(ctx, raw, BurstConfig{QuietPeriod: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err = wrapped.ReadMessage(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestBurstBridgeClosedEvents(t *testing.T) {
	s := newRouteSession()
	close(s.events)
	if err := pumpOut(t.Context(), &fakeChannel{}, s, nil, &bridgeState{done: make(chan struct{})}); err != nil {
		t.Fatal(err)
	}
}
