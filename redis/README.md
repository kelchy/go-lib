# redis

A small Redis client wrapper: get/set with TTL, key listing, and a
distributed lock. It also satisfies the structural client interface the
[`cache`](../cache/README.md) module's `cache/redisstore` store expects,
so it can back a shared cache without the cache module importing Redis.

```bash
go get github.com/kelchy/go-lib/redis
```

```go
client, err := redis.New(os.Getenv("REDIS_URI"))
if err != nil {
	log.Fatal(err)
}

client.Set(ctx, "key", "value", 10*time.Second)
value, err := client.Get(ctx, "key")
client.SetNX(ctx, "key", "value", 10*time.Second) // only if absent
client.Del(ctx, "key")
keys, err := client.Keys(ctx, "*")
ttl, err := client.TTL(ctx, "key")

locked, err := client.Lock(ctx, "job", 20*time.Second)
client.Unlock(ctx, "job")
```

For TLS with client certificates use
`redis.NewSecure(uri, clientCertPath, clientKeyPath, skipVerify)` —
`skipVerify` should only be true locally. See
[`example/redis_example.go`](example/redis_example.go) for a runnable
example.
