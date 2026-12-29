package cache_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kelchy/go-lib/cache"
)

func evictions(obs *fakeObserver) int {
	obs.mu.Lock()
	defer obs.mu.Unlock()
	n := 0
	for _, r := range obs.counters {
		if r == "evicted" {
			n++
		}
	}
	return n
}

func TestMaxEntriesEvictsExpiredBeforeLive(t *testing.T) {
	clock := newClock()
	obs := &fakeObserver{}
	c := mustNew(t, cache.Config[string, string]{
		Mode:       cache.Fallback,
		MaxStale:   time.Hour,
		MaxEntries: 2,
		Now:        clock.Now,
		Observer:   obs,
		Load: func(context.Context, string) (string, error) {
			return "", errBoom
		},
	})
	ctx := context.Background()
	_ = c.Set(ctx, "a", "A")
	clock.Advance(2 * time.Hour) // a is past MaxStale
	_ = c.Set(ctx, "b", "B")
	_ = c.Set(ctx, "c", "C") // full: expired a goes, live b stays
	if n := evictions(obs); n != 1 {
		t.Fatalf("evictions = %d, want 1", n)
	}
	if _, err := c.Get(ctx, "a"); !errors.Is(err, errBoom) {
		t.Fatalf("Get(a) err = %v, want load error (a evicted)", err)
	}
	if v, err := c.Get(ctx, "b"); err != nil || v != "B" {
		t.Fatalf("Get(b) = %q, %v; want B fallback", v, err)
	}
	if v, err := c.Get(ctx, "c"); err != nil || v != "C" {
		t.Fatalf("Get(c) = %q, %v; want C fallback", v, err)
	}
}

func TestMaxEntriesEvictsOldestLiveFirst(t *testing.T) {
	clock := newClock()
	obs := &fakeObserver{}
	var loads atomic.Int32
	c := mustNew(t, cache.Config[string, string]{
		Mode:       cache.TTL,
		TTL:        time.Hour,
		MaxEntries: 2,
		Now:        clock.Now,
		Observer:   obs,
		Load: func(_ context.Context, key string) (string, error) {
			loads.Add(1)
			return "loaded-" + key, nil
		},
	})
	ctx := context.Background()
	_ = c.Set(ctx, "a", "A")
	clock.Advance(time.Minute)
	_ = c.Set(ctx, "b", "B")
	clock.Advance(time.Minute)
	_ = c.Set(ctx, "c", "C") // full, none expired: oldest (a) goes
	if v, _ := c.Get(ctx, "b"); v != "B" {
		t.Fatalf("Get(b) = %q, want B hit", v)
	}
	if v, _ := c.Get(ctx, "c"); v != "C" {
		t.Fatalf("Get(c) = %q, want C hit", v)
	}
	if loads.Load() != 0 {
		t.Fatalf("loads = %d, want 0 (b and c still cached)", loads.Load())
	}
	if v, _ := c.Get(ctx, "a"); v != "loaded-a" {
		t.Fatalf("Get(a) = %q, want loaded-a (a was evicted)", v)
	}
	// Updating an existing key in a full store evicts nothing.
	before := evictions(obs)
	_ = c.Set(ctx, "c", "C2")
	if n := evictions(obs); n != before {
		t.Fatalf("evictions after update = %d, want %d", n, before)
	}
}

func TestMaxEntriesTieBreaksByStoreOrder(t *testing.T) {
	clock := newClock()
	c := mustNew(t, cache.Config[string, string]{
		Mode:       cache.Periodic,
		Every:      time.Hour,
		MaxEntries: 2,
		Now:        clock.Now,
		LoadAll: func(context.Context) (map[string]string, error) {
			return nil, nil
		},
	})
	ctx := context.Background()
	_ = c.Set(ctx, "a", "A")
	_ = c.Set(ctx, "b", "B") // same StoredAt as a
	_ = c.Set(ctx, "c", "C") // evicts a, stored first
	if _, err := c.Get(ctx, "a"); !errors.Is(err, cache.ErrNotCached) {
		t.Fatalf("Get(a) err = %v, want ErrNotCached", err)
	}
	if v, _ := c.Get(ctx, "b"); v != "B" {
		t.Fatalf("Get(b) = %q, want B", v)
	}
}

func TestMaxEntriesZeroIsUnboundedAndCustomStoreUnaffected(t *testing.T) {
	obs := &fakeObserver{}
	c := mustNew(t, cache.Config[string, string]{
		Mode:     cache.Periodic,
		Every:    time.Hour,
		Observer: obs,
		LoadAll: func(context.Context) (map[string]string, error) {
			return nil, nil
		},
	})
	ctx := context.Background()
	for _, k := range []string{"a", "b", "c", "d", "e"} {
		_ = c.Set(ctx, k, k)
	}
	for _, k := range []string{"a", "b", "c", "d", "e"} {
		if v, err := c.Get(ctx, k); err != nil || v != k {
			t.Fatalf("Get(%s) = %q, %v", k, v, err)
		}
	}
	if n := evictions(obs); n != 0 {
		t.Fatalf("evictions = %d, want 0 with MaxEntries zero", n)
	}

	store := newFakeStore()
	custom := mustNew(t, cache.Config[string, string]{
		Mode:       cache.Periodic,
		Every:      time.Hour,
		MaxEntries: 1,
		Store:      store,
		LoadAll: func(context.Context) (map[string]string, error) {
			return nil, nil
		},
	})
	for _, k := range []string{"a", "b", "c"} {
		_ = custom.Set(ctx, k, k)
	}
	if n, _ := store.Len(ctx); n != 3 {
		t.Fatalf("custom store Len = %d, want 3 (MaxEntries does not bound it)", n)
	}
}

func TestMaxEntriesServeStaleKeepsStaleUseful(t *testing.T) {
	clock := newClock()
	c := mustNew(t, cache.Config[string, string]{
		Mode:       cache.TTL,
		TTL:        10 * time.Minute,
		ServeStale: true,
		MaxStale:   time.Hour,
		MaxEntries: 2,
		Now:        clock.Now,
		Load: func(context.Context, string) (string, error) {
			return "", errBoom
		},
	})
	ctx := context.Background()
	_ = c.Set(ctx, "a", "A")
	clock.Advance(30 * time.Minute) // past TTL, within MaxStale
	_ = c.Set(ctx, "b", "B")
	_ = c.Set(ctx, "c", "C") // evicts oldest, a
	if v, err := c.Get(ctx, "b"); err != nil || v != "B" {
		t.Fatalf("Get(b) = %q, %v; want B", v, err)
	}
}

// blockingLoader blocks until released, signalling when it starts.
type blockingLoader struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	loads   atomic.Int32
	val     string
	err     error
}

func newBlockingLoader(val string, err error) *blockingLoader {
	return &blockingLoader{started: make(chan struct{}), release: make(chan struct{}), val: val, err: err}
}

func (l *blockingLoader) load(context.Context, string) (string, error) {
	l.loads.Add(1)
	l.once.Do(func() { close(l.started) })
	<-l.release
	return l.val, l.err
}

func TestLeaderReturnsWhenItsContextEnds(t *testing.T) {
	for name, timeout := range map[string]time.Duration{
		"with timeout":    5 * time.Second,
		"without timeout": 0,
	} {
		t.Run(name, func(t *testing.T) {
			loader := newBlockingLoader("v", nil)
			c := mustNew(t, cache.Config[string, string]{
				Mode:    cache.TTL,
				TTL:     time.Hour,
				Timeout: timeout,
				Load:    loader.load,
			})
			leaderCtx, cancel := context.WithCancel(context.Background())
			leaderDone := make(chan error, 1)
			go func() {
				_, err := c.Get(leaderCtx, "k")
				leaderDone <- err
			}()
			<-loader.started
			followerDone := make(chan string, 1)
			go func() {
				v, err := c.Get(context.Background(), "k")
				if err != nil {
					followerDone <- "err: " + err.Error()
					return
				}
				followerDone <- v
			}()
			cancel()
			select {
			case err := <-leaderDone:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("leader err = %v, want context.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("leader did not return after its context ended")
			}
			close(loader.release)
			select {
			case v := <-followerDone:
				if v != "v" {
					t.Fatalf("follower = %q, want v", v)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("follower did not get the loaded value")
			}
			// The load stored its result after the leader left.
			if v, err := c.Get(context.Background(), "k"); err != nil || v != "v" {
				t.Fatalf("next Get = %q, %v; want v hit", v, err)
			}
			if n := loader.loads.Load(); n != 1 {
				t.Fatalf("loads = %d, want 1", n)
			}
		})
	}
}

func TestLeaderCancelledNotFoundStillRemembered(t *testing.T) {
	loader := newBlockingLoader("", errGone)
	c := mustNew(t, cache.Config[string, string]{
		Mode:     cache.TTL,
		TTL:      time.Hour,
		Timeout:  5 * time.Second,
		NotFound: errGone,
		MissTTL:  time.Hour,
		Load:     loader.load,
	})
	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := c.Get(leaderCtx, "k")
		leaderDone <- err
	}()
	<-loader.started
	cancel()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader err = %v, want context.Canceled", err)
	}
	close(loader.release)
	// Wait for the detached load to remember the miss.
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, err := c.Get(context.Background(), "k")
		if errors.Is(err, errGone) && loader.loads.Load() == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("miss not remembered; loads = %d", loader.loads.Load())
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDetachedLoadBoundedByTimeout(t *testing.T) {
	c := mustNew(t, cache.Config[string, string]{
		Mode:    cache.TTL,
		TTL:     time.Hour,
		Timeout: 50 * time.Millisecond,
		Load: func(ctx context.Context, _ string) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
	})
	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := c.Get(leaderCtx, "k")
		leaderDone <- err
	}()
	cancel()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader err = %v, want context.Canceled", err)
	}
	// A follower joining the detached load is released by Timeout,
	// not left waiting on work that outlives its bound.
	if _, err := c.Get(context.Background(), "k"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("follower err = %v, want context.DeadlineExceeded", err)
	}
}

// Without Timeout, a load nobody is waiting on any more is
// cancelled: a Load that only stops on cancellation must not run
// forever once its only caller has left.
func TestLoadCancelledWhenLastWaiterLeavesWithoutTimeout(t *testing.T) {
	started := make(chan struct{})
	loadDone := make(chan error, 1)
	c := mustNew(t, cache.Config[string, string]{
		Mode: cache.Fallback,
		Load: func(ctx context.Context, _ string) (string, error) {
			close(started)
			<-ctx.Done()
			loadDone <- ctx.Err()
			return "", ctx.Err()
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	getDone := make(chan error, 1)
	go func() {
		_, err := c.Get(ctx, "k")
		getDone <- err
	}()
	<-started
	cancel()
	if err := <-getDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("Get err = %v, want context.Canceled", err)
	}
	select {
	case err := <-loadDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("load ctx err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("load was not cancelled after its last waiter left")
	}
}

// Without Timeout, a follower still waiting keeps the load alive
// after the leader leaves; it is not cancelled until nobody waits.
func TestFollowerKeepsLoadAliveWithoutTimeout(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	cancelled := make(chan struct{})
	var once sync.Once
	c := mustNew(t, cache.Config[string, string]{
		Mode: cache.Fallback,
		Load: func(ctx context.Context, _ string) (string, error) {
			once.Do(func() { close(started) })
			select {
			case <-release:
				return "v", nil
			case <-ctx.Done():
				close(cancelled)
				return "", ctx.Err()
			}
		},
	})
	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := c.Get(leaderCtx, "k")
		leaderDone <- err
	}()
	<-started
	followerDone := make(chan string, 1)
	go func() {
		v, err := c.Get(context.Background(), "k")
		if err != nil {
			followerDone <- "err: " + err.Error()
			return
		}
		followerDone <- v
	}()
	// Give the follower time to join the in-flight load.
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader err = %v, want context.Canceled", err)
	}
	select {
	case <-cancelled:
		t.Fatal("load was cancelled while a follower was still waiting")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case v := <-followerDone:
		if v != "v" {
			t.Fatalf("follower = %q, want v", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("follower did not get the loaded value")
	}
}

func TestRefreshWithTimeout(t *testing.T) {
	c := mustNew(t, cache.Config[string, string]{
		Mode:    cache.Periodic,
		Every:   time.Hour,
		Timeout: time.Hour,
		LoadAll: func(context.Context) (map[string]string, error) {
			return map[string]string{"k": "v"}, nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err := c.Get(context.Background(), "k"); err != nil || v != "v" {
		t.Fatalf("Get(k) = %q, %v; want v", v, err)
	}
}
