package cache_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kelchy/go-lib/cache"
	"github.com/kelchy/go-lib/common"
)

var errBoom = errors.New("boom")
var errGone = errors.New("gone")

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)} }

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t = f.t.Add(d)
}

type fakeStore struct {
	mu      sync.Mutex
	entries map[string]cache.Entry[string]
	getErr  error
	setErr  error
	delErr  error
	lenErr  error
}

func newFakeStore() *fakeStore { return &fakeStore{entries: map[string]cache.Entry[string]{}} }

func (s *fakeStore) Get(_ context.Context, key string) (cache.Entry[string], bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getErr != nil {
		return cache.Entry[string]{}, false, s.getErr
	}
	e, ok := s.entries[key]
	return e, ok, nil
}

func (s *fakeStore) Set(_ context.Context, key string, e cache.Entry[string]) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.setErr != nil {
		return s.setErr
	}
	s.entries[key] = e
	return nil
}

func (s *fakeStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.delErr != nil {
		return s.delErr
	}
	delete(s.entries, key)
	return nil
}

func (s *fakeStore) Len(_ context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lenErr != nil {
		return 0, s.lenErr
	}
	return len(s.entries), nil
}

type fakeSpan struct{ ended bool }

func (s *fakeSpan) SetAttributes(...common.Attr) {}
func (s *fakeSpan) RecordError(error)            {}
func (s *fakeSpan) SetStatus(common.SpanStatus)  {}
func (s *fakeSpan) End()                         { s.ended = true }

type fakeObserver struct {
	mu       sync.Mutex
	counters []string
	spans    []string
}

func (o *fakeObserver) Start(ctx context.Context, name string, _ ...common.Attr) (context.Context, common.Span) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.spans = append(o.spans, name)
	return ctx, &fakeSpan{}
}

func (o *fakeObserver) Histogram(context.Context, string, float64, ...common.Attr) {}

func (o *fakeObserver) Counter(_ context.Context, _ string, _ int64, attrs ...common.Attr) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, a := range attrs {
		if a.Key == "cache.result" {
			o.counters = append(o.counters, fmt.Sprint(a.Value))
		}
	}
}

func mustNew(t *testing.T, cfg cache.Config[string, string]) *cache.Cache[string, string] {
	t.Helper()
	c, err := cache.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestModeString(t *testing.T) {
	for mode, want := range map[cache.Mode]string{
		cache.Fallback: "fallback", cache.TTL: "ttl", cache.Periodic: "periodic", cache.Mode(9): "unknown",
	} {
		if got := mode.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", int(mode), got, want)
		}
	}
}

func TestNewValidation(t *testing.T) {
	load := func(context.Context, string) (string, error) { return "", nil }
	loadAll := func(context.Context) (map[string]string, error) { return nil, nil }
	for name, cfg := range map[string]cache.Config[string, string]{
		"bad mode":            {Mode: cache.Mode(9), Load: load},
		"no load":             {},
		"periodic no all":     {Mode: cache.Periodic, Every: time.Second},
		"ttl no ttl":          {Mode: cache.TTL, Load: load},
		"periodic no every":   {Mode: cache.Periodic, LoadAll: loadAll},
		"negative timeout":    {Load: load, Timeout: -time.Second},
		"negative maxstale":   {Load: load, MaxStale: -time.Second},
		"negative missttl":    {Load: load, MissTTL: -time.Second},
		"negative maxentries": {Load: load, MaxEntries: -1},
	} {
		if _, err := cache.New(cfg); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestFallback(t *testing.T) {
	clock := newClock()
	obs := &fakeObserver{}
	var mu sync.Mutex
	fail := false
	c := mustNew(t, cache.Config[string, string]{
		Now: clock.Now, Observer: obs, NotFound: errGone,
		Load: func(_ context.Context, key string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if fail {
				return "", errBoom
			}
			if key == "gone" {
				return "", fmt.Errorf("lookup: %w", errGone)
			}
			return "v-" + key, nil
		},
	})
	ctx := context.Background()
	if v, err := c.Get(ctx, "a"); err != nil || v != "v-a" {
		t.Fatalf("Get = %q, %v", v, err)
	}
	mu.Lock()
	fail = true
	mu.Unlock()
	if v, err := c.Get(ctx, "a"); err != nil || v != "v-a" {
		t.Fatalf("fallback Get = %q, %v", v, err)
	}
	if _, err := c.Get(ctx, "b"); !errors.Is(err, errBoom) {
		t.Fatalf("uncached failure err = %v", err)
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	if _, err := c.Get(ctx, "gone"); !errors.Is(err, errGone) {
		t.Fatalf("notfound err = %v", err)
	}
	// NotFound evicts a previously cached value.
	if err := c.Set(ctx, "gone", "old"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, "gone"); !errors.Is(err, errGone) {
		t.Fatalf("notfound evict err = %v", err)
	}
	mu.Lock()
	fail = true
	mu.Unlock()
	if _, err := c.Get(ctx, "gone"); !errors.Is(err, errBoom) {
		t.Fatalf("evicted value served, err = %v", err)
	}
	if len(obs.counters) == 0 || len(obs.spans) == 0 {
		t.Fatalf("observer not called: %+v", obs)
	}
}

func TestFallbackTimeout(t *testing.T) {
	var mu sync.Mutex
	hang := false
	c := mustNew(t, cache.Config[string, string]{
		Timeout: 20 * time.Millisecond,
		Load: func(ctx context.Context, _ string) (string, error) {
			mu.Lock()
			h := hang
			mu.Unlock()
			if h {
				<-ctx.Done()
				return "", ctx.Err()
			}
			return "v", nil
		},
	})
	ctx := context.Background()
	if _, err := c.Get(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	hang = true
	mu.Unlock()
	if v, err := c.Get(ctx, "a"); err != nil || v != "v" {
		t.Fatalf("timeout fallback = %q, %v", v, err)
	}
}

func TestTTL(t *testing.T) {
	for _, serveStale := range []bool{true, false} {
		clock := newClock()
		calls := 0
		fail := false
		c := mustNew(t, cache.Config[string, string]{
			Mode: cache.TTL, TTL: time.Minute, Now: clock.Now, ServeStale: serveStale,
			Load: func(context.Context, string) (string, error) {
				calls++
				if fail {
					return "", errBoom
				}
				return fmt.Sprint(calls), nil
			},
		})
		ctx := context.Background()
		if v, _ := c.Get(ctx, "a"); v != "1" {
			t.Fatalf("first = %q", v)
		}
		clock.Advance(30 * time.Second)
		if v, _ := c.Get(ctx, "a"); v != "1" || calls != 1 {
			t.Fatalf("hit = %q calls %d", v, calls)
		}
		clock.Advance(time.Minute)
		if v, _ := c.Get(ctx, "a"); v != "2" {
			t.Fatalf("reload = %q", v)
		}
		clock.Advance(time.Minute)
		fail = true
		v, err := c.Get(ctx, "a")
		if serveStale && (v != "2" || err != nil) {
			t.Fatalf("stale = %q, %v", v, err)
		}
		if !serveStale && !errors.Is(err, errBoom) {
			t.Fatalf("no-stale err = %v", err)
		}
	}
}

func TestMaxStale(t *testing.T) {
	for _, mode := range []cache.Mode{cache.Fallback, cache.TTL} {
		for _, maxStale := range []time.Duration{5 * time.Minute, 0} {
			clock := newClock()
			obs := &fakeObserver{}
			fail := false
			c := mustNew(t, cache.Config[string, string]{
				Mode: mode, TTL: time.Minute, ServeStale: true,
				MaxStale: maxStale, Now: clock.Now, Observer: obs,
				Load: func(context.Context, string) (string, error) {
					if fail {
						return "", errBoom
					}
					return "v", nil
				},
			})
			ctx := context.Background()
			if v, err := c.Get(ctx, "a"); err != nil || v != "v" {
				t.Fatalf("mode %v maxStale %v: Get = %q, %v", mode, maxStale, v, err)
			}
			fail = true
			// At the bound the kept answer is still served; with no
			// bound it is served however old it is.
			clock.Advance(5 * time.Minute)
			if v, err := c.Get(ctx, "a"); err != nil || v != "v" {
				t.Fatalf("mode %v maxStale %v at bound: Get = %q, %v", mode, maxStale, v, err)
			}
			clock.Advance(time.Nanosecond)
			v, err := c.Get(ctx, "a")
			if maxStale == 0 {
				if err != nil || v != "v" {
					t.Fatalf("mode %v unbounded: Get = %q, %v", mode, v, err)
				}
				continue
			}
			if !errors.Is(err, errBoom) {
				t.Fatalf("mode %v past bound: err = %v, want load error", mode, err)
			}
			found := false
			for _, result := range obs.counters {
				if result == "stale_refused" {
					found = true
				}
			}
			if !found {
				t.Fatalf("mode %v past bound: counters %v, want stale_refused", mode, obs.counters)
			}
		}
	}
}

func TestPeriodicGet(t *testing.T) {
	ctx := context.Background()
	c := mustNew(t, cache.Config[string, string]{
		Mode: cache.Periodic, Every: time.Second,
		LoadAll: func(context.Context) (map[string]string, error) { return map[string]string{"a": "1"}, nil },
	})
	if _, err := c.Get(ctx, "a"); !errors.Is(err, cache.ErrNotCached) {
		t.Fatalf("miss err = %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- c.Run(runCtx) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if v, err := c.Get(ctx, "a"); err == nil && v == "1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("refresh did not populate")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}

	withLoader := mustNew(t, cache.Config[string, string]{
		Mode: cache.Periodic, Every: time.Second,
		LoadAll: func(context.Context) (map[string]string, error) { return nil, nil },
		Load:    func(context.Context, string) (string, error) { return "loaded", nil },
	})
	if v, err := withLoader.Get(ctx, "x"); err != nil || v != "loaded" {
		t.Fatalf("miss load = %q, %v", v, err)
	}
	if v, err := withLoader.Get(ctx, "x"); err != nil || v != "loaded" {
		t.Fatalf("hit = %q, %v", v, err)
	}
}

func TestRunWrongModeAndRefreshError(t *testing.T) {
	c := mustNew(t, cache.Config[string, string]{
		Load: func(context.Context, string) (string, error) { return "", nil },
	})
	if err := c.Run(context.Background()); err == nil {
		t.Fatal("expected Run error in Fallback mode")
	}

	var mu sync.Mutex
	calls := 0
	p := mustNew(t, cache.Config[string, string]{
		Mode: cache.Periodic, Every: 5 * time.Millisecond,
		LoadAll: func(context.Context) (map[string]string, error) {
			mu.Lock()
			defer mu.Unlock()
			calls++
			if calls == 1 {
				return map[string]string{"a": "1"}, nil
			}
			return nil, errBoom
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := calls
		mu.Unlock()
		if n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ticker did not refresh")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if v, err := p.Get(context.Background(), "a"); err != nil || v != "1" {
		t.Fatalf("failed refresh lost value: %q, %v", v, err)
	}
}

func TestRefreshDoesNotUndoSetOrDelete(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	c := mustNew(t, cache.Config[string, string]{
		Mode: cache.Periodic, Every: time.Hour,
		LoadAll: func(context.Context) (map[string]string, error) {
			once.Do(func() { close(started) })
			<-release
			return map[string]string{"a": "bulk", "b": "bulk"}, nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	if err := c.Set(ctx, "pre", "existing"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	<-started
	if err := c.Set(ctx, "a", "local"); err != nil {
		t.Fatal(err)
	}
	if err := c.Set(ctx, "b", "local"); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if v, err := c.Get(ctx, "a"); err == nil && v == "local" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("local Set was undone or refresh never applied")
		}
		time.Sleep(time.Millisecond)
	}
	// Give refresh a chance to wrongly resurrect b, then check.
	time.Sleep(20 * time.Millisecond)
	if _, err := c.Get(ctx, "b"); !errors.Is(err, cache.ErrNotCached) {
		t.Fatalf("deleted key resurrected, err = %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSingleflight(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	release := make(chan struct{})
	c := mustNew(t, cache.Config[string, string]{
		Load: func(context.Context, string) (string, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			<-release
			return "v", nil
		},
	})
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v, err := c.Get(context.Background(), "a"); err != nil || v != "v" {
				t.Errorf("Get = %q, %v", v, err)
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("loader calls = %d, want 1", calls)
	}
}

func TestSingleflightFollowerCancel(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	c := mustNew(t, cache.Config[string, string]{
		Load: func(context.Context, string) (string, error) {
			once.Do(func() { close(started) })
			<-release
			return "v", nil
		},
	})
	leader := make(chan error, 1)
	go func() {
		_, err := c.Get(context.Background(), "a")
		leader <- err
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	follower := make(chan error, 1)
	go func() {
		_, err := c.Get(ctx, "a")
		follower <- err
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()
	if err := <-follower; !errors.Is(err, context.Canceled) {
		t.Fatalf("follower err = %v", err)
	}
	close(release)
	if err := <-leader; err != nil {
		t.Fatal(err)
	}
}

func TestLoadRacingSetAndDelete(t *testing.T) {
	for _, tc := range []struct {
		name    string
		loadErr error
		act     func(*cache.Cache[string, string]) error
		want    string
		wantErr error
	}{
		{"set wins on error", errBoom, func(c *cache.Cache[string, string]) error {
			return c.Set(context.Background(), "a", "newer")
		}, "newer", nil},
		{"delete wins on error", errBoom, func(c *cache.Cache[string, string]) error {
			return c.Delete(context.Background(), "a")
		}, "", errBoom},
		{"set not overwritten on success", nil, func(c *cache.Cache[string, string]) error {
			return c.Set(context.Background(), "a", "newer")
		}, "loaded", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			fail := false
			c := mustNew(t, cache.Config[string, string]{
				Load: func(context.Context, string) (string, error) {
					once.Do(func() { close(started) })
					<-release
					if fail {
						return "", errBoom
					}
					return "loaded", nil
				},
			})
			type result struct {
				v   string
				err error
			}
			done := make(chan result, 1)
			go func() {
				v, err := c.Get(context.Background(), "a")
				done <- result{v, err}
			}()
			<-started
			if err := tc.act(c); err != nil {
				t.Fatal(err)
			}
			// Loader error is decided by tc via a second cache below;
			// here release with the configured outcome.
			fail = tc.loadErr != nil
			close(release)
			got := <-done
			if got.v != tc.want || !errors.Is(got.err, tc.wantErr) {
				t.Fatalf("Get = %q, %v; want %q, %v", got.v, got.err, tc.want, tc.wantErr)
			}
			if tc.name == "set not overwritten on success" {
				fail = true
				if v, err := c.Get(context.Background(), "a"); err != nil || v != "newer" {
					t.Fatalf("cached = %q, %v; want newer", v, err)
				}
			}
		})
	}
}

func TestReady(t *testing.T) {
	ctx := context.Background()
	c := mustNew(t, cache.Config[string, string]{
		Load: func(context.Context, string) (string, error) { return "v", nil },
	})
	if err := c.Ready(ctx); !errors.Is(err, cache.ErrNotReady) {
		t.Fatalf("empty Ready = %v", err)
	}
	if _, err := c.Get(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := c.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := c.Ready(ctx); err != nil {
		t.Fatalf("Ready after successful load = %v", err)
	}

	probeErr := errors.New("source down")
	down := true
	p := mustNew(t, cache.Config[string, string]{
		Load: func(context.Context, string) (string, error) { return "v", nil },
		Probe: func(context.Context) error {
			if down {
				return probeErr
			}
			return nil
		},
	})
	if err := p.Ready(ctx); !errors.Is(err, probeErr) {
		t.Fatalf("probe Ready = %v", err)
	}
	if err := p.Set(ctx, "a", "v"); err != nil {
		t.Fatal(err)
	}
	if err := p.Ready(ctx); err != nil {
		t.Fatalf("fallback Ready = %v", err)
	}
	down = false
	if err := p.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := p.Ready(ctx); err != nil {
		t.Fatalf("probe-ok Ready = %v", err)
	}
}

func TestStoreErrorsAndNilContext(t *testing.T) {
	store := newFakeStore()
	fail := false
	c := mustNew(t, cache.Config[string, string]{
		Store: store,
		Load: func(context.Context, string) (string, error) {
			if fail {
				return "", errBoom
			}
			return "v", nil
		},
	})
	//nolint:staticcheck // nil context tolerance is under test
	if v, err := c.Get(nil, "a"); err != nil || v != "v" {
		t.Fatalf("nil ctx Get = %q, %v", v, err)
	}
	store.mu.Lock()
	store.getErr = errBoom
	store.mu.Unlock()
	fail = true
	if _, err := c.Get(context.Background(), "a"); !errors.Is(err, errBoom) {
		t.Fatalf("store+load error = %v", err)
	}
	fail = false
	if v, err := c.Get(context.Background(), "a"); err != nil || v != "v" {
		t.Fatalf("store error then load = %q, %v", v, err)
	}
	store.mu.Lock()
	store.getErr = nil
	store.setErr = errBoom
	store.delErr = errBoom
	store.lenErr = errBoom
	store.mu.Unlock()
	//nolint:staticcheck // nil context tolerance is under test
	if err := c.Set(nil, "a", "v"); !errors.Is(err, errBoom) {
		t.Fatalf("Set err = %v", err)
	}
	//nolint:staticcheck // nil context tolerance is under test
	if err := c.Delete(nil, "a"); !errors.Is(err, errBoom) {
		t.Fatalf("Delete err = %v", err)
	}
	// Loaded flag still makes Ready pass despite Len error.
	//nolint:staticcheck // nil context tolerance is under test
	if err := c.Ready(nil); err != nil {
		t.Fatalf("Ready = %v", err)
	}
}

func TestMemoryStore(t *testing.T) {
	s := cache.NewMemoryStore[string, int]()
	ctx := context.Background()
	if _, ok, err := s.Get(ctx, "a"); ok || err != nil {
		t.Fatalf("miss = %v, %v", ok, err)
	}
	if err := s.Set(ctx, "a", cache.Entry[int]{Value: 1}); err != nil {
		t.Fatal(err)
	}
	if e, ok, err := s.Get(ctx, "a"); !ok || err != nil || e.Value != 1 {
		t.Fatalf("get = %+v, %v, %v", e, ok, err)
	}
	if n, err := s.Len(ctx); n != 1 || err != nil {
		t.Fatalf("len = %d, %v", n, err)
	}
	if err := s.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Len(ctx); n != 0 {
		t.Fatalf("len after delete = %d", n)
	}
}
