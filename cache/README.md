# Cache

`cache` is a generic cache in front of a slow or unreliable source,
filled by a loader function the caller provides. The same type works
for database documents, HTTP responses or anything else.

```go
c, err := cache.New(cache.Config[string, Config]{
    Mode:     cache.Fallback,
    Timeout:  time.Second,
    NotFound: store.ErrNotFound,
    Load:     store.Get, // func(ctx, id) (Config, error)
})
cfg, err := c.Get(ctx, tenantID)
```

## Modes

- **Fallback** always loads, so answers stay current, and serves the
  last good answer only when a load fails or times out. A definite
  not-found (`Config.NotFound`) evicts instead of serving stale.
  Writes go to the source first, then `Set` after the write-through
  (or just let the next `Get` read it back).
- **TTL** serves an answer until it is older than `Config.TTL`, then
  loads again. `ServeStale` keeps serving the stale answer when a
  reload fails.
- **Periodic** serves every read from the cache while a caller-owned
  `Run` loop bulk-refreshes every `Config.Every` via `LoadAll`. A
  successful refresh is additive by default: keys absent from the
  returned set are kept. Set `Config.ReplaceOnRefresh` when
  `LoadAll` returns the whole set (an allow-list or membership
  set): a successful refresh then removes keys this cache stored
  that are no longer returned, so a deleted record stops being
  served. Leave it off when callers `Set` keys outside `LoadAll`'s
  set and expect them to survive a refresh. A failed refresh keeps
  the last good copy, and a refresh never undoes a newer local
  `Set` or `Delete` it raced with. With a store shared by several
  caches (for example Redis), a key is removed only by the cache
  that stored it; a replica that never stored a key will not
  remove it. `Load`
  is optional and loads a single missing key.

`MissTTL` is opt-in negative caching: when `Load` returns an error
matching `Config.NotFound`, the miss is remembered for `MissTTL` and
repeated `Get`s return that error without calling `Load` again.
Zero (the default) remembers nothing. A `Set`, a `Delete`, a
successful load, or a refresh returning the key clears the
remembered miss; other load errors are never remembered. The miss
memory is bounded (1024 keys, oldest dropped first), so unknown
keys cannot grow it without limit.

`MaxStale` bounds how old a kept answer may be when it is served
after a failed load, in Fallback mode and in TTL mode with
`ServeStale`: an answer older than `MaxStale` is refused and the
load's error is returned instead, so a long outage does not keep
acting on old answers. Zero (the default) means no bound.

Concurrent loads of the same key collapse into one (singleflight).
The load runs in its own goroutine, detached from every caller's
context: a caller whose context ends returns at once, leader
included, while the load carries on for the others and still stores
its result. `Timeout` bounds that detached load separate from the
caller's context, so a hung source falls back quickly, and with
`Timeout` set the load finishes within it even after every caller
has left. Without `Timeout`, the load is cancelled once no caller
is waiting on it any more, so a `Load` that only stops on
cancellation cannot run forever. Background refresh happens only
in `Run`, which stops when its context is cancelled.

`Ready` reports whether the cache can serve: an optional `Probe`
answers, or there is something cached to fall back on, or a load or
refresh has already succeeded.

## Storage

In memory by default, per process, no dependencies. The default
store is unbounded unless `Config.MaxEntries` is set: setting a new
key into a full store first drops entries past their usefulness
(older than the mode's TTL or `MaxStale`), then the oldest by
`StoredAt`, freeing only what that `Set` needs. Zero (the default)
keeps today's unbounded store. A custom `Store` is unaffected by
`MaxEntries`; the Redis store relies on Redis eviction. For a cache
shared by all replicas, use the `redisstore` sub-package:

```go
client, err := redis.New(uri) // github.com/kelchy/go-lib/redis
shared, err := redisstore.New(redisstore.Config[string, Config]{Client: client})
c, err := cache.New(cache.Config[string, Config]{Load: loadConfig, Store: shared})
```

Values are JSON-encoded by default; `redisstore.Config.Codec` plugs in
another encoding, and `Key` encodes non-string keys. Importing only
`cache` does not import Redis.

## Observability

Opt-in via `Config.Observer` (a `common.Observer`, for example the
otel singleton). Nil means no telemetry and no extra import. Loads and
refreshes emit `cache.load` / `cache.refresh` spans and a
`cache.load.duration` histogram; every request counts into
`cache.requests` with `cache.mode` and `cache.result`
(`hit`, `load`, `fallback`, `stale_refused`, `not_found`,
`miss_cached`, `evicted`, `load_error`, `miss`, `refresh`,
`refresh_error`,
`store_error`)
attributes. Keys and
values are never recorded.
