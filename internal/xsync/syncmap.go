package xsync

import "sync"

// SyncMap is a generic thread-safe map.
type SyncMap[K comparable, V any] struct {
	mu sync.RWMutex
	m  map[K]V
}

// NewSyncMap creates a new empty SyncMap.
func NewSyncMap[K comparable, V any]() *SyncMap[K, V] {
	return &SyncMap[K, V]{m: make(map[K]V)}
}

// Load retrieves a value by key. The boolean indicates whether the key was found.
func (s *SyncMap[K, V]) Load(key K) (V, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.m[key]
	return v, ok
}

// Store sets the value for a key.
func (s *SyncMap[K, V]) Store(key K, value V) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[key] = value
}

// Delete removes a key from the map.
func (s *SyncMap[K, V]) Delete(key K) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key)
}

// Range calls fn sequentially for each key-value pair. If fn returns false, iteration stops.
//
// It iterates over a snapshot taken under the lock and calls fn with the lock
// released, so fn may block, take other locks, or call back into the map.
// Entries stored or deleted after the snapshot are not reflected.
func (s *SyncMap[K, V]) Range(fn func(K, V) bool) {
	type entry struct {
		k K
		v V
	}
	s.mu.RLock()
	entries := make([]entry, 0, len(s.m))
	for k, v := range s.m {
		entries = append(entries, entry{k, v})
	}
	s.mu.RUnlock()

	for _, e := range entries {
		if !fn(e.k, e.v) {
			return
		}
	}
}

// LoadOrStore returns the existing value if the key exists, or stores and returns the given value.
// The loaded boolean is true if the value was already present.
func (s *SyncMap[K, V]) LoadOrStore(key K, value V) (actual V, loaded bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[key]
	if ok {
		return v, true
	}
	s.m[key] = value
	return value, false
}

// LoadAndDelete atomically loads and deletes a key. The loaded boolean is true if the key was found.
func (s *SyncMap[K, V]) LoadAndDelete(key K) (V, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[key]
	if ok {
		delete(s.m, key)
	}
	return v, ok
}

// Len returns the number of entries in the map.
func (s *SyncMap[K, V]) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.m)
}
