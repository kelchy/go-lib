package cache

import (
	"context"
	"sync"
	"time"
)

// MemoryStore is the default in-memory Store. The zero value is not
// usable; construct it with NewMemoryStore.
type MemoryStore[K comparable, V any] struct {
	mu         sync.RWMutex
	entries    map[K]memEntry[V]
	seq        uint64
	maxEntries int
	staleAfter time.Duration
	now        func() time.Time
	onEvict    func(ctx context.Context, key K)
}

type memEntry[V any] struct {
	entry Entry[V]
	seq   uint64
}

// NewMemoryStore returns an empty, unbounded in-memory store. Use
// Config.MaxEntries to bound the default store a Cache creates.
func NewMemoryStore[K comparable, V any]() *MemoryStore[K, V] {
	return &MemoryStore[K, V]{entries: map[K]memEntry[V]{}}
}

// newBoundedMemoryStore returns the default store for a Cache:
// unbounded when maxEntries is zero, otherwise setting a new key
// into a full store evicts expired entries first (older than
// staleAfter, when set), then the oldest by StoredAt, freeing only
// what the Set needs. onEvict is called for each evicted key.
func newBoundedMemoryStore[K comparable, V any](maxEntries int, staleAfter time.Duration, now func() time.Time, onEvict func(ctx context.Context, key K)) *MemoryStore[K, V] {
	return &MemoryStore[K, V]{
		entries:    map[K]memEntry[V]{},
		maxEntries: maxEntries,
		staleAfter: staleAfter,
		now:        now,
		onEvict:    onEvict,
	}
}

// Get returns the entry for key, if present.
func (s *MemoryStore[K, V]) Get(_ context.Context, key K) (Entry[V], bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.entries[key]
	return e.entry, ok, nil
}

// Set stores entry for key, evicting first when the store is
// bounded and full and key is new.
func (s *MemoryStore[K, V]) Set(ctx context.Context, key K, entry Entry[V]) error {
	s.mu.Lock()
	var evicted []K
	if _, exists := s.entries[key]; !exists {
		for s.maxEntries > 0 && len(s.entries) >= s.maxEntries {
			victim := s.victim()
			delete(s.entries, victim)
			evicted = append(evicted, victim)
		}
	}
	s.seq++
	s.entries[key] = memEntry[V]{entry: entry, seq: s.seq}
	s.mu.Unlock()
	if s.onEvict != nil {
		for _, k := range evicted {
			s.onEvict(ctx, k)
		}
	}
	return nil
}

// victim picks the next key to evict: expired entries first
// (oldest first), then the oldest by StoredAt. Ties go to the
// entry stored first. The caller holds s.mu and the store is
// non-empty. The scan is linear in the store size per eviction,
// which is fine at the sizes MaxEntries is meant to bound.
func (s *MemoryStore[K, V]) victim() K {
	var best K
	var bestEntry memEntry[V]
	bestExpired := false
	first := true
	now := s.now()
	for k, e := range s.entries {
		expired := s.staleAfter > 0 && now.Sub(e.entry.StoredAt) > s.staleAfter
		if first || (expired && !bestExpired) ||
			(expired == bestExpired && (e.entry.StoredAt.Before(bestEntry.entry.StoredAt) ||
				(e.entry.StoredAt.Equal(bestEntry.entry.StoredAt) && e.seq < bestEntry.seq))) {
			best, bestEntry, bestExpired, first = k, e, expired, false
		}
	}
	return best
}

// Delete evicts key.
func (s *MemoryStore[K, V]) Delete(_ context.Context, key K) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, key)
	return nil
}

// Len returns how many entries are stored.
func (s *MemoryStore[K, V]) Len(_ context.Context) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.entries), nil
}
