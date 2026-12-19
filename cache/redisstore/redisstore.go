// Package redisstore is a Redis-backed cache.Store, so several
// replicas share one cached copy and a restarted process starts warm.
// It lives in a sub-package so users of the in-memory store do not
// import Redis. Values are encoded with a pluggable codec, JSON by
// default.
package redisstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kelchy/go-lib/cache"
)

// Client is the subset of the go-lib redis client this store uses.
// redis.Client from github.com/kelchy/go-lib/redis satisfies it.
type Client interface {
	Get(ctx context.Context, key string) (string, error)
	Set(ctx context.Context, key string, value string, ttl time.Duration) (string, error)
	Del(ctx context.Context, key string) (int64, error)
	Keys(ctx context.Context, match string) ([]string, error)
}

// Codec encodes a value for storage.
type Codec[V any] interface {
	Marshal(v V) ([]byte, error)
	Unmarshal(data []byte) (V, error)
}

type jsonCodec[V any] struct{}

func (jsonCodec[V]) Marshal(v V) ([]byte, error) { return json.Marshal(v) }

func (jsonCodec[V]) Unmarshal(data []byte) (V, error) {
	var v V
	err := json.Unmarshal(data, &v)
	return v, err
}

// Config configures a Store.
type Config[K comparable, V any] struct {
	// Client is required.
	Client Client
	// Prefix namespaces every Redis key. It defaults to "cache:".
	Prefix string
	// Key encodes a cache key as a Redis key suffix. It defaults to
	// fmt.Sprint, which is fine for string and integer keys.
	Key func(K) string
	// Codec defaults to JSON.
	Codec Codec[V]
}

// Store is a Redis-backed cache.Store.
type Store[K comparable, V any] struct {
	client Client
	prefix string
	key    func(K) string
	codec  Codec[V]
}

type envelope struct {
	Value    []byte    `json:"value"`
	StoredAt time.Time `json:"stored_at"`
}

// New validates cfg and returns a Store.
func New[K comparable, V any](cfg Config[K, V]) (*Store[K, V], error) {
	if cfg.Client == nil {
		return nil, errors.New("redisstore: Client is required")
	}
	s := &Store[K, V]{
		client: cfg.Client,
		prefix: cfg.Prefix,
		key:    cfg.Key,
		codec:  cfg.Codec,
	}
	if s.prefix == "" {
		s.prefix = "cache:"
	}
	if s.key == nil {
		s.key = func(k K) string { return fmt.Sprint(k) }
	}
	if s.codec == nil {
		s.codec = jsonCodec[V]{}
	}
	return s, nil
}

func (s *Store[K, V]) redisKey(key K) string { return s.prefix + s.key(key) }

// Get returns the entry for key, if present.
func (s *Store[K, V]) Get(ctx context.Context, key K) (cache.Entry[V], bool, error) {
	raw, err := s.client.Get(ctx, s.redisKey(key))
	if err != nil {
		return cache.Entry[V]{}, false, err
	}
	if raw == "" {
		return cache.Entry[V]{}, false, nil
	}
	var env envelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return cache.Entry[V]{}, false, err
	}
	val, err := s.codec.Unmarshal(env.Value)
	if err != nil {
		return cache.Entry[V]{}, false, err
	}
	return cache.Entry[V]{Value: val, StoredAt: env.StoredAt}, true, nil
}

// Set stores entry for key with no Redis expiry; freshness is the
// cache mode's decision, based on Entry.StoredAt.
func (s *Store[K, V]) Set(ctx context.Context, key K, entry cache.Entry[V]) error {
	data, err := s.codec.Marshal(entry.Value)
	if err != nil {
		return err
	}
	// An envelope of bytes and a time always marshals.
	raw, _ := json.Marshal(envelope{Value: data, StoredAt: entry.StoredAt})
	_, err = s.client.Set(ctx, s.redisKey(key), string(raw), 0)
	return err
}

// Delete evicts key.
func (s *Store[K, V]) Delete(ctx context.Context, key K) error {
	_, err := s.client.Del(ctx, s.redisKey(key))
	return err
}

// Len returns how many entries are stored under the prefix.
func (s *Store[K, V]) Len(ctx context.Context) (int, error) {
	keys, err := s.client.Keys(ctx, s.prefix+"*")
	if err != nil {
		return 0, err
	}
	return len(keys), nil
}
