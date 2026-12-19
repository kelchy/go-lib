package cache

import (
	"context"
	"sync"
)

// MemoryStore is the default in-memory Store. The zero value is not
// usable; construct it with NewMemoryStore.
type MemoryStore[K comparable, V any] struct {
	mu      sync.RWMutex
	entries map[K]Entry[V]
}

// NewMemoryStore returns an empty in-memory store.
func NewMemoryStore[K comparable, V any]() *MemoryStore[K, V] {
	return &MemoryStore[K, V]{entries: map[K]Entry[V]{}}
}

// Get returns the entry for key, if present.
func (s *MemoryStore[K, V]) Get(_ context.Context, key K) (Entry[V], bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.entries[key]
	return entry, ok, nil
}

// Set stores entry for key.
func (s *MemoryStore[K, V]) Set(_ context.Context, key K, entry Entry[V]) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[key] = entry
	return nil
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
