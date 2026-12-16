package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// memoryStoreSweepInterval bounds how often MemoryStore scans for expired
// entries that were never read again.
const memoryStoreSweepInterval = time.Minute

// MemoryStore is an opt-in development store, mppx's Store.memory. It does
// not protect across processes or restarts; production replicas must share a
// persistent Store. PutIfAbsent keeps keys until they are deleted; only keys
// stored with PutIfAbsentUntil or PutUntil expire.
type MemoryStore struct {
	mu        sync.Mutex
	values    map[string]string
	expiries  map[string]time.Time
	lastSweep time.Time
}

var (
	_ ExpiringStore    = (*MemoryStore)(nil)
	_ ExpiringPutStore = (*MemoryStore)(nil)
	_ AtomicStore      = (*MemoryStore)(nil)
)

// NewMemoryStore constructs an in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{values: map[string]string{}}
}

// Get loads a value. An entry whose expiry has passed is reported as missing.
func (s *MemoryStore) Get(_ context.Context, key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictExpiredLocked(key, time.Now())
	value, ok := s.values[key]
	return value, ok, nil
}

// Put stores a value, replacing any existing entry and its expiry.
func (s *MemoryStore) Put(_ context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = value
	delete(s.expiries, key)
	return nil
}

// PutUntil stores a value, replacing any existing entry and its expiry, and
// keeps it until expiresAt. It returns an error, storing nothing, when
// expiresAt is not in the future.
func (s *MemoryStore) PutUntil(_ context.Context, key, value string, expiresAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if !expiresAt.After(now) {
		return errPutUntilPast
	}
	s.sweepExpiredLocked(now)
	s.setLocked(key, value, expiresAt)
	return nil
}

// errPutUntilPast reports a PutUntil whose expiry is not in the future, as
// mppx rejects a ttlMs that is not positive.
var errPutUntilPast = errors.New("store: PutUntil expiry must be in the future")

// PutIfAbsent stores a value only when the key is unused or its entry has
// expired. The entry never expires.
func (s *MemoryStore) PutIfAbsent(_ context.Context, key, value string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictExpiredLocked(key, time.Now())
	if _, exists := s.values[key]; exists {
		return false, nil
	}
	s.values[key] = value
	return true, nil
}

// PutIfAbsentUntil stores a value only when the key is unused or expired, and
// keeps it until expiresAt. It stores nothing and returns false when
// expiresAt is not in the future.
func (s *MemoryStore) PutIfAbsentUntil(_ context.Context, key, value string, expiresAt time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.sweepExpiredLocked(now)
	s.evictExpiredLocked(key, now)
	if !expiresAt.After(now) {
		return false, nil
	}
	if _, exists := s.values[key]; exists {
		return false, nil
	}
	s.setLocked(key, value, expiresAt)
	return true, nil
}

// Update atomically applies the Change fn computes from key's current value,
// mppx's AtomicStore.update, holding the store's lock across fn, so it never
// conflicts or retries. fn must not call the store. An expired entry is
// missing to fn; ChangeSet writes a value that never expires, as Put does.
func (s *MemoryStore) Update(_ context.Context, key string, fn UpdateFunc) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictExpiredLocked(key, time.Now())
	current, ok := s.values[key]
	change, err := fn(current, ok)
	if err != nil {
		return err
	}
	switch change.Op {
	case ChangeNoop:
	case ChangeSet:
		s.values[key] = change.Value
		delete(s.expiries, key)
	case ChangeDelete:
		delete(s.values, key)
		delete(s.expiries, key)
	default:
		return fmt.Errorf("store: unknown change op %d", change.Op)
	}
	return nil
}

// Delete removes a value.
func (s *MemoryStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, key)
	delete(s.expiries, key)
	return nil
}

// setLocked stores value until expiresAt.
func (s *MemoryStore) setLocked(key, value string, expiresAt time.Time) {
	if s.expiries == nil {
		s.expiries = map[string]time.Time{}
	}
	s.values[key] = value
	s.expiries[key] = expiresAt
}

// evictExpiredLocked drops key when its expiry has passed.
func (s *MemoryStore) evictExpiredLocked(key string, now time.Time) {
	if expiresAt, ok := s.expiries[key]; ok && !now.Before(expiresAt) {
		delete(s.values, key)
		delete(s.expiries, key)
	}
}

// sweepExpiredLocked drops every expired entry, at most once per
// memoryStoreSweepInterval, so keys that are never read again do not
// accumulate.
func (s *MemoryStore) sweepExpiredLocked(now time.Time) {
	if now.Sub(s.lastSweep) < memoryStoreSweepInterval {
		return
	}
	s.lastSweep = now
	for key, expiresAt := range s.expiries {
		if !now.Before(expiresAt) {
			delete(s.values, key)
			delete(s.expiries, key)
		}
	}
}
