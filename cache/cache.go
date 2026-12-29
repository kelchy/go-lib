// Package cache is a generic cache in front of a slow or unreliable
// source. A caller-provided loader fills it, so the same type works for
// database documents, HTTP responses or anything else.
//
// Three modes trade freshness against load on the source:
//
//   - Fallback always loads and serves the last good answer only when a
//     load fails or times out: accuracy first, disaster mitigation.
//   - TTL serves an answer until it is older than the configured TTL,
//     then loads again, optionally serving stale on a failed reload.
//   - Periodic serves every read from the cache while a caller-owned
//     Run loop refreshes the whole set on an interval.
//
// Storage is in memory by default. The redisstore sub-package provides
// a Redis-backed store so replicas share one copy; importing only this
// package does not import Redis. Observability is opt-in through
// Config.Observer: nil means no telemetry and no extra import.
package cache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/kelchy/go-lib/common"
)

// Mode selects how Get balances freshness against load on the source.
type Mode int

const (
	// Fallback always loads; the last good answer is served only when a
	// load fails or times out.
	Fallback Mode = iota
	// TTL serves a cached answer until it is older than Config.TTL.
	TTL
	// Periodic serves reads from the cache; Run refreshes it in bulk.
	Periodic
)

// String returns the mode name.
func (m Mode) String() string {
	switch m {
	case Fallback:
		return "fallback"
	case TTL:
		return "ttl"
	case Periodic:
		return "periodic"
	default:
		return "unknown"
	}
}

// ErrNotCached is returned by Get in Periodic mode for a key that is not
// cached when no single-key loader is configured.
var ErrNotCached = errors.New("cache: key not cached")

// ErrNotReady is returned by Ready when nothing is cached, no load or
// refresh has succeeded yet, and no probe is configured.
var ErrNotReady = errors.New("cache: not ready")

// Loader loads the current value for one key from the source.
type Loader[K comparable, V any] func(ctx context.Context, key K) (V, error)

// BulkLoader loads the whole set for Periodic refresh.
type BulkLoader[K comparable, V any] func(ctx context.Context) (map[K]V, error)

// Entry is one stored answer and when it was stored.
type Entry[V any] struct {
	Value    V
	StoredAt time.Time
}

// Store is where cached answers live. Implementations must be safe for
// concurrent use. Get reports ok=false for a missing key.
type Store[K comparable, V any] interface {
	Get(ctx context.Context, key K) (entry Entry[V], ok bool, err error)
	Set(ctx context.Context, key K, entry Entry[V]) error
	Delete(ctx context.Context, key K) error
	Len(ctx context.Context) (int, error)
}

// Config configures a Cache. Load is required except in Periodic mode,
// where LoadAll is required and Load is an optional miss loader.
type Config[K comparable, V any] struct {
	Load    Loader[K, V]
	LoadAll BulkLoader[K, V]
	Mode    Mode
	// TTL is how long an answer is served in TTL mode.
	TTL time.Duration
	// Every is the refresh interval in Periodic mode.
	Every time.Duration
	// Timeout bounds one load or refresh, separate from the caller's
	// context, so a hung source falls back quickly. A load runs
	// detached from its callers: with Timeout it finishes within
	// Timeout even after every caller has left, so its result is
	// still stored; without Timeout it is cancelled once no caller
	// is waiting on it any more.
	Timeout time.Duration
	// NotFound is a load error (matched with errors.Is) that evicts the
	// key instead of falling back to the last good answer.
	NotFound error
	// ServeStale serves the stale answer in TTL mode when a reload
	// fails. It has no effect in other modes.
	ServeStale bool
	// MaxStale bounds how old a kept answer may be when it is served
	// after a failed load, in Fallback mode and in TTL mode with
	// ServeStale. An answer older than MaxStale is refused and the
	// load's error is returned instead. Zero means no bound.
	MaxStale time.Duration
	// ReplaceOnRefresh makes a successful Periodic refresh replace
	// the whole set: keys this Cache stored that are absent from
	// the returned set are removed, so a deleted record stops
	// being served. The default (false) is today's additive
	// refresh, which keeps absent keys. It has no effect in other
	// modes.
	ReplaceOnRefresh bool
	// MaxEntries bounds the default in-memory store: setting a new
	// key into a full store first drops entries past their
	// usefulness (older than the mode's TTL or MaxStale), then the
	// oldest by StoredAt, observed as cache.result="evicted".
	// Zero (the default) keeps today's unbounded store. A custom
	// Store is unaffected; the redis store relies on Redis
	// eviction.
	MaxEntries int
	// MissTTL remembers a NotFound load error for this long: a Get
	// within that time returns the remembered error without calling
	// Load. Zero (the default) keeps no miss memory. A Set, a
	// Delete, a successful load, or a refresh returning the key
	// clears the remembered miss. Only errors matching NotFound
	// are remembered.
	MissTTL time.Duration
	// Probe optionally reports whether the source answers, for Ready.
	Probe func(ctx context.Context) error
	// Store defaults to an in-memory store.
	Store Store[K, V]
	// Observer is opt-in telemetry; nil discards it.
	Observer common.Observer
	// Now defaults to time.Now; tests can supply a fake clock.
	Now func() time.Time
}

type call[V any] struct {
	done chan struct{}
	val  V
	err  error
	// waiters counts the callers still waiting on this load and
	// cancel stops it; both are guarded by Cache.mu. Without a
	// Timeout, the last waiter to leave cancels the load, so a
	// Load that only stops on cancellation cannot run forever
	// once nobody is waiting for its result.
	waiters int
	cancel  context.CancelFunc
}

// maxMissEntries bounds the remembered-miss memory; the oldest
// remembered miss is dropped first.
const maxMissEntries = 1024

type miss struct {
	err     error
	expires time.Time
	seq     uint64
}

// Cache is a generic cache filled by a loader. It is safe for
// concurrent use. Concurrent loads of the same key collapse into one.
type Cache[K comparable, V any] struct {
	cfg   Config[K, V]
	store Store[K, V]
	obs   common.Observer
	now   func() time.Time

	mu      sync.Mutex
	calls   map[K]*call[V]
	gen     map[K]uint64
	stored  map[K]struct{}
	misses  map[K]miss
	missSeq uint64
	loaded  bool
}

// New validates cfg and returns a Cache.
func New[K comparable, V any](cfg Config[K, V]) (*Cache[K, V], error) {
	switch cfg.Mode {
	case Fallback, TTL, Periodic:
	default:
		return nil, fmt.Errorf("cache: unknown mode %d", int(cfg.Mode))
	}
	if cfg.Mode != Periodic && cfg.Load == nil {
		return nil, errors.New("cache: Load is required")
	}
	if cfg.Mode == Periodic && cfg.LoadAll == nil {
		return nil, errors.New("cache: LoadAll is required in Periodic mode")
	}
	if cfg.Mode == TTL && cfg.TTL <= 0 {
		return nil, errors.New("cache: TTL must be positive in TTL mode")
	}
	if cfg.Mode == Periodic && cfg.Every <= 0 {
		return nil, errors.New("cache: Every must be positive in Periodic mode")
	}
	if cfg.Timeout < 0 {
		return nil, errors.New("cache: Timeout must not be negative")
	}
	if cfg.MaxStale < 0 {
		return nil, errors.New("cache: MaxStale must not be negative")
	}
	if cfg.MissTTL < 0 {
		return nil, errors.New("cache: MissTTL must not be negative")
	}
	if cfg.MaxEntries < 0 {
		return nil, errors.New("cache: MaxEntries must not be negative")
	}
	c := &Cache[K, V]{
		cfg:    cfg,
		store:  cfg.Store,
		obs:    cfg.Observer,
		now:    cfg.Now,
		calls:  map[K]*call[V]{},
		gen:    map[K]uint64{},
		stored: map[K]struct{}{},
		misses: map[K]miss{},
	}
	if c.obs == nil {
		c.obs = common.NoopObserver{}
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.store == nil {
		c.store = newBoundedMemoryStore[K, V](cfg.MaxEntries, c.staleAfter(), c.now,
			func(ctx context.Context, key K) {
				c.untrack(key)
				c.observe(ctx, "evicted")
			})
	}
	return c, nil
}

func (c *Cache[K, V]) observe(ctx context.Context, result string) {
	common.AddCounter(c.obs, ctx, "cache.requests", 1,
		common.StringAttr("cache.mode", c.cfg.Mode.String()),
		common.StringAttr("cache.result", result))
}

// staleAfter is how long a stored entry stays useful, for eviction
// order in the bounded in-memory store. Zero means entries never
// expire for eviction: Fallback without MaxStale keeps its last good
// answer indefinitely, and Periodic serves entries until refreshed.
func (c *Cache[K, V]) staleAfter() time.Duration {
	switch c.cfg.Mode {
	case TTL:
		if c.cfg.ServeStale && c.cfg.MaxStale > c.cfg.TTL {
			return c.cfg.MaxStale
		}
		return c.cfg.TTL
	case Fallback:
		return c.cfg.MaxStale
	default: // Periodic
		return 0
	}
}

func (c *Cache[K, V]) loadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.cfg.Timeout > 0 {
		return context.WithTimeout(context.WithoutCancel(ctx), c.cfg.Timeout)
	}
	return ctx, func() {}
}

// detachedLoadContext is loadContext for a single-key load, which
// runs in its own goroutine: always detached from the caller's
// context, so a cancelled caller does not fail the others waiting
// on the same load. Timeout bounds it when set. Without Timeout
// the returned cancel stops it when its last waiter leaves (see
// load), so it never outlives everyone waiting on it. Refresh and
// Probe keep loadContext, so cancelling Run or Ready still stops
// them when no Timeout is set.
func (c *Cache[K, V]) detachedLoadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.cfg.Timeout > 0 {
		return context.WithTimeout(context.WithoutCancel(ctx), c.cfg.Timeout)
	}
	return context.WithCancel(context.WithoutCancel(ctx))
}

func (c *Cache[K, V]) generation(key K) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen[key]
}

// track records that this Cache stored key, so a replacing Periodic
// refresh can remove it when it leaves the loaded set. Keys stored
// by another Cache sharing the same store are not tracked here and
// are left alone.
func (c *Cache[K, V]) track(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stored[key] = struct{}{}
}

func (c *Cache[K, V]) untrack(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.stored, key)
}

func (c *Cache[K, V]) clearMiss(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.misses, key)
}

// rememberedMiss returns the remembered NotFound error for key while
// it is still within MissTTL.
func (c *Cache[K, V]) rememberedMiss(key K) (error, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.misses[key]
	if !ok {
		return nil, false
	}
	if !c.now().Before(m.expires) {
		delete(c.misses, key)
		return nil, false
	}
	return m.err, true
}

func (c *Cache[K, V]) rememberMiss(key K, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.misses) >= maxMissEntries {
		var oldest K
		var oldestSeq uint64
		first := true
		for k, m := range c.misses {
			if first || m.seq < oldestSeq {
				oldest, oldestSeq, first = k, m.seq, false
			}
		}
		delete(c.misses, oldest)
	}
	c.missSeq++
	c.misses[key] = miss{err: err, expires: c.now().Add(c.cfg.MissTTL), seq: c.missSeq}
}

// Get returns the value for key according to the configured mode.
func (c *Cache[K, V]) Get(ctx context.Context, key K) (V, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	entry, ok, err := c.store.Get(ctx, key)
	if err != nil {
		c.observe(ctx, "store_error")
		ok = false
	}
	switch c.cfg.Mode {
	case TTL:
		if ok && c.now().Sub(entry.StoredAt) < c.cfg.TTL {
			c.observe(ctx, "hit")
			return entry.Value, nil
		}
	case Periodic:
		if ok {
			c.observe(ctx, "hit")
			return entry.Value, nil
		}
		if c.cfg.Load == nil {
			c.observe(ctx, "miss")
			var zero V
			return zero, ErrNotCached
		}
	case Fallback:
	}
	if missErr, remembered := c.rememberedMiss(key); remembered {
		c.observe(ctx, "miss_cached")
		var zero V
		return zero, missErr
	}
	return c.load(ctx, key, entry, ok)
}

// load collapses concurrent loads of key into one. The load runs
// in its own goroutine owned by the cache, detached from every
// caller's context and bounded by Timeout when set, so the leader
// returns when its own context ends just like a follower, while
// the load carries on for the remaining waiters and still stores
// its result. Without Timeout, the last waiter to leave cancels
// the load: nobody is waiting for it, and a Load that only stops
// on cancellation must not run forever. With Timeout the load is
// left to finish within Timeout so its result is stored.
func (c *Cache[K, V]) load(ctx context.Context, key K, fallback Entry[V], hasFallback bool) (V, error) {
	c.mu.Lock()
	inFlight, ok := c.calls[key]
	if !ok {
		loadCtx, cancel := c.detachedLoadContext(ctx)
		inFlight = &call[V]{done: make(chan struct{}), cancel: cancel}
		c.calls[key] = inFlight
		go func() {
			defer cancel()
			inFlight.val, inFlight.err = c.doLoad(loadCtx, key, fallback, hasFallback)
			close(inFlight.done)
			c.mu.Lock()
			delete(c.calls, key)
			c.mu.Unlock()
		}()
	}
	inFlight.waiters++
	c.mu.Unlock()
	select {
	case <-inFlight.done:
		return inFlight.val, inFlight.err
	case <-ctx.Done():
		c.mu.Lock()
		inFlight.waiters--
		last := inFlight.waiters == 0
		c.mu.Unlock()
		if last && c.cfg.Timeout == 0 {
			inFlight.cancel()
		}
		var zero V
		return zero, ctx.Err()
	}
}

func (c *Cache[K, V]) doLoad(loadCtx context.Context, key K, fallback Entry[V], hasFallback bool) (V, error) {
	gen := c.generation(key)
	spanCtx, span := c.obs.Start(loadCtx, "cache.load",
		common.StringAttr("cache.mode", c.cfg.Mode.String()))
	start := c.now()
	val, err := c.cfg.Load(spanCtx, key)
	c.obs.Histogram(loadCtx, "cache.load.duration", c.now().Sub(start).Seconds(),
		common.StringAttr("cache.mode", c.cfg.Mode.String()))
	if err == nil {
		common.SetSpanStatus(span, common.SpanStatusSuccess)
		span.End()
		if c.generation(key) == gen {
			_ = c.store.Set(loadCtx, key, Entry[V]{Value: val, StoredAt: c.now()})
			c.track(key)
		}
		c.clearMiss(key)
		c.mu.Lock()
		c.loaded = true
		c.mu.Unlock()
		c.observe(loadCtx, "load")
		return val, nil
	}
	span.RecordError(err)
	common.SetSpanStatus(span, common.SpanStatusFailure)
	span.End()

	if c.cfg.NotFound != nil && errors.Is(err, c.cfg.NotFound) {
		// A Set or Delete that raced the load is newer than its
		// result: never evict or remember a miss over it.
		if c.generation(key) != gen {
			if entry, ok, getErr := c.store.Get(loadCtx, key); getErr == nil && ok {
				c.observe(loadCtx, "fallback")
				return entry.Value, nil
			}
			var zero V
			return zero, err
		}
		_ = c.store.Delete(loadCtx, key)
		c.untrack(key)
		if c.cfg.MissTTL > 0 {
			c.rememberMiss(key, err)
		}
		c.observe(loadCtx, "not_found")
		var zero V
		return zero, err
	}
	// A Set or Delete that raced the load is newer than its result.
	if c.generation(key) != gen {
		if entry, ok, getErr := c.store.Get(loadCtx, key); getErr == nil && ok {
			c.observe(loadCtx, "fallback")
			return entry.Value, nil
		}
		var zero V
		return zero, err
	}
	if hasFallback && (c.cfg.Mode == Fallback || c.cfg.ServeStale) {
		if c.cfg.MaxStale > 0 && c.now().Sub(fallback.StoredAt) > c.cfg.MaxStale {
			c.observe(loadCtx, "stale_refused")
			var zero V
			return zero, err
		}
		c.observe(loadCtx, "fallback")
		return fallback.Value, nil
	}
	c.observe(loadCtx, "load_error")
	var zero V
	return zero, err
}

// Set stores val for key, for use after a write-through to the source.
// A load or refresh already in flight will not overwrite it.
func (c *Cache[K, V]) Set(ctx context.Context, key K, val V) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	c.gen[key]++
	c.mu.Unlock()
	if err := c.store.Set(ctx, key, Entry[V]{Value: val, StoredAt: c.now()}); err != nil {
		return err
	}
	c.track(key)
	c.clearMiss(key)
	return nil
}

// Delete evicts key.
func (c *Cache[K, V]) Delete(ctx context.Context, key K) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	c.gen[key]++
	c.mu.Unlock()
	if err := c.store.Delete(ctx, key); err != nil {
		return err
	}
	c.untrack(key)
	c.clearMiss(key)
	return nil
}

// Run refreshes the cache immediately and then every Config.Every,
// until ctx is cancelled, when it returns nil. A failed refresh keeps
// the last good copy and the loop continues. Run is owned by the
// caller. It is only valid in Periodic mode.
func (c *Cache[K, V]) Run(ctx context.Context) error {
	if c.cfg.Mode != Periodic {
		return errors.New("cache: Run is only valid in Periodic mode")
	}
	c.refresh(ctx)
	ticker := time.NewTicker(c.cfg.Every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			c.refresh(ctx)
		}
	}
}

func (c *Cache[K, V]) refresh(ctx context.Context) {
	c.mu.Lock()
	snapshot := make(map[K]uint64, len(c.gen))
	for k, g := range c.gen {
		snapshot[k] = g
	}
	storedSnapshot := make([]K, 0, len(c.stored))
	for k := range c.stored {
		storedSnapshot = append(storedSnapshot, k)
	}
	c.mu.Unlock()

	loadCtx, cancel := c.loadContext(ctx)
	defer cancel()
	spanCtx, span := c.obs.Start(loadCtx, "cache.refresh")
	start := c.now()
	values, err := c.cfg.LoadAll(spanCtx)
	c.obs.Histogram(ctx, "cache.load.duration", c.now().Sub(start).Seconds(),
		common.StringAttr("cache.mode", c.cfg.Mode.String()))
	if err != nil {
		span.RecordError(err)
		common.SetSpanStatus(span, common.SpanStatusFailure)
		span.End()
		c.observe(ctx, "refresh_error")
		return
	}
	common.SetSpanStatus(span, common.SpanStatusSuccess)
	span.End()
	for key, val := range values {
		c.clearMiss(key)
		// Never undo a Set or Delete that raced this refresh.
		if c.generation(key) == snapshot[key] {
			_ = c.store.Set(ctx, key, Entry[V]{Value: val, StoredAt: c.now()})
			c.track(key)
		}
	}
	if c.cfg.ReplaceOnRefresh {
		// A successful refresh replaces the set: remove keys this
		// Cache stored before the refresh that are absent from it,
		// unless a Set or Delete raced the refresh.
		for _, key := range storedSnapshot {
			if _, present := values[key]; present {
				continue
			}
			if c.generation(key) == snapshot[key] {
				_ = c.store.Delete(ctx, key)
				c.untrack(key)
			}
		}
	}
	c.mu.Lock()
	c.loaded = true
	c.mu.Unlock()
	c.observe(ctx, "refresh")
}

// Ready reports whether the cache can serve: the probe answers, or
// there is something cached to fall back on, or a load or refresh has
// already succeeded. With a probe, its error is returned when the
// source is down and nothing is cached.
func (c *Cache[K, V]) Ready(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.cfg.Probe != nil {
		probeCtx, cancel := c.loadContext(ctx)
		err := c.cfg.Probe(probeCtx)
		cancel()
		if err == nil {
			return nil
		}
		if c.hasEntries(ctx) {
			return nil
		}
		return err
	}
	if c.hasEntries(ctx) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded {
		return nil
	}
	return ErrNotReady
}

func (c *Cache[K, V]) hasEntries(ctx context.Context) bool {
	n, err := c.store.Len(ctx)
	return err == nil && n > 0
}
