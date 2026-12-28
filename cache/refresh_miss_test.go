package cache_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kelchy/go-lib/cache"
)

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPeriodicRefreshReplacesSet(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprint("replaceOnRefresh=", replace), func(t *testing.T) {
			var mu sync.Mutex
			values := map[string]string{"a": "1", "b": "1"}
			var loadErr error
			c := mustNew(t, cache.Config[string, string]{
				Mode: cache.Periodic, Every: 5 * time.Millisecond, ReplaceOnRefresh: replace,
				LoadAll: func(context.Context) (map[string]string, error) {
					mu.Lock()
					defer mu.Unlock()
					if loadErr != nil {
						return nil, loadErr
					}
					out := make(map[string]string, len(values))
					for k, v := range values {
						out[k] = v
					}
					return out, nil
				},
			})
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- c.Run(ctx) }()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}()
			get := func(key string) (string, error) { return c.Get(context.Background(), key) }
			waitFor(t, "first refresh", func() bool {
				v, err := get("b")
				return err == nil && v == "1"
			})

			// b leaves the set; a is updated.
			mu.Lock()
			values = map[string]string{"a": "2"}
			mu.Unlock()
			waitFor(t, "second refresh", func() bool {
				v, err := get("a")
				return err == nil && v == "2"
			})
			// Give a replacing refresh its chance, then check b.
			time.Sleep(20 * time.Millisecond)
			v, err := get("b")
			if !replace {
				if err != nil || v != "1" {
					t.Fatalf("default additive b = %q, %v; want kept", v, err)
				}
			} else if !errors.Is(err, cache.ErrNotCached) {
				t.Fatalf("absent b = %q, %v; want removed", v, err)
			}

			// A failed refresh removes nothing.
			mu.Lock()
			loadErr = errBoom
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			if v, err := get("a"); err != nil || v != "2" {
				t.Fatalf("failed refresh a = %q, %v", v, err)
			}

			// An empty set empties the cache but Ready still passes.
			mu.Lock()
			loadErr = nil
			values = map[string]string{}
			mu.Unlock()
			if replace {
				waitFor(t, "empty refresh", func() bool {
					_, err := get("a")
					return errors.Is(err, cache.ErrNotCached)
				})
			} else {
				time.Sleep(20 * time.Millisecond)
				if v, err := get("a"); err != nil || v != "2" {
					t.Fatalf("default additive empty refresh a = %q, %v", v, err)
				}
			}
			if err := c.Ready(context.Background()); err != nil {
				t.Fatalf("Ready after empty refresh = %v", err)
			}
		})
	}
}

func TestRefreshRemovalDoesNotUndoRacedSet(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	calls := 0
	var mu sync.Mutex
	c := mustNew(t, cache.Config[string, string]{
		Mode: cache.Periodic, Every: time.Hour, ReplaceOnRefresh: true,
		LoadAll: func(context.Context) (map[string]string, error) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				return map[string]string{"old": "1", "kept": "1"}, nil
			}
			once.Do(func() { close(started) })
			<-release
			return map[string]string{"kept": "2"}, nil
		},
	})
	// First Run populates the set; the ticker is an hour out, so a
	// second Run drives the next refresh immediately.
	firstCtx, firstCancel := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() { firstDone <- c.Run(firstCtx) }()
	waitFor(t, "first refresh", func() bool {
		_, err := c.Get(context.Background(), "old")
		return err == nil
	})
	firstCancel()
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}()
	<-started
	// Raced Set of a key absent from the new set survives removal;
	// "old", stored before the refresh and absent, is removed.
	if err := c.Set(context.Background(), "raced", "local"); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitFor(t, "second refresh", func() bool {
		v, err := c.Get(context.Background(), "kept")
		return err == nil && v == "2"
	})
	time.Sleep(20 * time.Millisecond)
	if v, err := c.Get(context.Background(), "raced"); err != nil || v != "local" {
		t.Fatalf("raced Set = %q, %v; want kept", v, err)
	}
	if _, err := c.Get(context.Background(), "old"); !errors.Is(err, cache.ErrNotCached) {
		t.Fatalf("absent old err = %v; want removed", err)
	}
}

func TestMissTTL(t *testing.T) {
	clock := newClock()
	obs := &fakeObserver{}
	var mu sync.Mutex
	calls := map[string]int{}
	present := map[string]bool{}
	c := mustNew(t, cache.Config[string, string]{
		Mode: cache.Periodic, Every: time.Hour, Now: clock.Now, Observer: obs,
		NotFound: errGone, MissTTL: time.Minute,
		LoadAll: func(context.Context) (map[string]string, error) {
			mu.Lock()
			defer mu.Unlock()
			out := map[string]string{}
			for k := range present {
				out[k] = "bulk-" + k
			}
			return out, nil
		},
		Load: func(_ context.Context, key string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			calls[key]++
			if key == "boom" {
				return "", errBoom
			}
			if present[key] {
				return "v-" + key, nil
			}
			return "", fmt.Errorf("lookup: %w", errGone)
		},
	})
	ctx := context.Background()
	loadCalls := func(key string) int {
		mu.Lock()
		defer mu.Unlock()
		return calls[key]
	}

	// Two Gets of an unknown key within MissTTL load once.
	for i := 0; i < 2; i++ {
		if _, err := c.Get(ctx, "x"); !errors.Is(err, errGone) {
			t.Fatalf("miss Get err = %v", err)
		}
	}
	if loadCalls("x") != 1 {
		t.Fatalf("x loads = %d, want 1", loadCalls("x"))
	}
	found := false
	for _, result := range obs.counters {
		if result == "miss_cached" {
			found = true
		}
	}
	if !found {
		t.Fatalf("counters %v, want miss_cached", obs.counters)
	}

	// After MissTTL the next Get loads again.
	clock.Advance(time.Minute)
	if _, err := c.Get(ctx, "x"); !errors.Is(err, errGone) {
		t.Fatalf("expired miss err = %v", err)
	}
	if loadCalls("x") != 2 {
		t.Fatalf("x loads after MissTTL = %d, want 2", loadCalls("x"))
	}

	// Set clears the remembered miss and serves at once.
	if err := c.Set(ctx, "x", "local"); err != nil {
		t.Fatal(err)
	}
	if v, err := c.Get(ctx, "x"); err != nil || v != "local" {
		t.Fatalf("after Set = %q, %v", v, err)
	}

	// Delete clears it too: the next Get loads again.
	if _, err := c.Get(ctx, "y"); !errors.Is(err, errGone) {
		t.Fatalf("y miss err = %v", err)
	}
	if err := c.Delete(ctx, "y"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, "y"); !errors.Is(err, errGone) {
		t.Fatalf("y after Delete err = %v", err)
	}
	if loadCalls("y") != 2 {
		t.Fatalf("y loads = %d, want 2", loadCalls("y"))
	}

	// A refresh returning the key clears the miss and serves it.
	mu.Lock()
	present["y"] = true
	mu.Unlock()
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- c.Run(runCtx) }()
	waitFor(t, "refresh with y", func() bool {
		v, err := c.Get(ctx, "y")
		return err == nil && v == "bulk-y"
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if loadCalls("y") != 2 {
		t.Fatalf("y loads after refresh = %d, want 2", loadCalls("y"))
	}

	// A non-NotFound error is not remembered.
	for i := 0; i < 2; i++ {
		if _, err := c.Get(ctx, "boom"); !errors.Is(err, errBoom) {
			t.Fatalf("boom err = %v", err)
		}
	}
	if loadCalls("boom") != 2 {
		t.Fatalf("boom loads = %d, want 2", loadCalls("boom"))
	}
}

func TestMissTTLZeroAndCap(t *testing.T) {
	ctx := context.Background()
	calls := 0
	zero := mustNew(t, cache.Config[string, string]{
		NotFound: errGone,
		Load: func(context.Context, string) (string, error) {
			calls++
			return "", errGone
		},
	})
	for i := 0; i < 2; i++ {
		if _, err := zero.Get(ctx, "x"); !errors.Is(err, errGone) {
			t.Fatalf("zero MissTTL err = %v", err)
		}
	}
	if calls != 2 {
		t.Fatalf("zero MissTTL loads = %d, want 2", calls)
	}

	// The miss memory is bounded: past the cap the oldest remembered
	// miss is dropped and loads again, the newest stays remembered.
	loads := map[string]int{}
	capped := mustNew(t, cache.Config[string, string]{
		NotFound: errGone, MissTTL: time.Hour,
		Load: func(_ context.Context, key string) (string, error) {
			loads[key]++
			return "", errGone
		},
	})
	const capEntries = 1024
	for i := 0; i <= capEntries; i++ {
		key := fmt.Sprintf("k%d", i)
		if _, err := capped.Get(ctx, key); !errors.Is(err, errGone) {
			t.Fatalf("%s err = %v", key, err)
		}
	}
	if _, err := capped.Get(ctx, "k0"); !errors.Is(err, errGone) {
		t.Fatalf("k0 err = %v", err)
	}
	if loads["k0"] != 2 {
		t.Fatalf("oldest miss loads = %d, want 2 (dropped at cap)", loads["k0"])
	}
	newest := fmt.Sprintf("k%d", capEntries)
	if _, err := capped.Get(ctx, newest); !errors.Is(err, errGone) {
		t.Fatalf("%s err = %v", newest, err)
	}
	if loads[newest] != 1 {
		t.Fatalf("newest miss loads = %d, want 1 (still remembered)", loads[newest])
	}
}

// A Set or Delete racing a NotFound load is newer than the load: the
// Set value survives, and no miss is remembered over either.
func TestSetRacingNotFoundLoadIsNotEvictedOrRemembered(t *testing.T) {
	for _, racedSet := range []bool{true, false} {
		t.Run(fmt.Sprint("racedSet=", racedSet), func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			var mu sync.Mutex
			calls := 0
			c := mustNew(t, cache.Config[string, string]{
				Mode: cache.Fallback, NotFound: errGone, MissTTL: time.Hour,
				Load: func(context.Context, string) (string, error) {
					mu.Lock()
					calls++
					n := calls
					mu.Unlock()
					if n == 1 {
						once.Do(func() { close(started) })
						<-release
						return "", errGone
					}
					if racedSet {
						return "7", nil
					}
					return "", errGone
				},
			})
			ctx := context.Background()
			type result struct {
				v   string
				err error
			}
			done := make(chan result, 1)
			go func() {
				v, err := c.Get(ctx, "k")
				done <- result{v, err}
			}()
			<-started
			if racedSet {
				if err := c.Set(ctx, "k", "7"); err != nil {
					t.Fatal(err)
				}
			} else if err := c.Delete(ctx, "k"); err != nil {
				t.Fatal(err)
			}
			close(release)
			first := <-done
			if racedSet {
				if first.err != nil || first.v != "7" {
					t.Fatalf("raced Get = %q, %v; want 7", first.v, first.err)
				}
			} else if !errors.Is(first.err, errGone) {
				t.Fatalf("raced Delete Get err = %v; want NotFound", first.err)
			}
			// No miss was remembered: the next Get loads again
			// instead of answering miss_cached.
			v, err := c.Get(ctx, "k")
			mu.Lock()
			n := calls
			mu.Unlock()
			if n != 2 {
				t.Fatalf("loads = %d, want 2 (no remembered miss)", n)
			}
			if racedSet {
				if err != nil || v != "7" {
					t.Fatalf("next Get = %q, %v; want 7", v, err)
				}
			} else if !errors.Is(err, errGone) {
				t.Fatalf("next Get err = %v; want NotFound", err)
			}
		})
	}
}
