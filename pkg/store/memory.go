package store

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// memoryStoreSweepInterval bounds how often MemoryStore scans for expired
// entries that were never read again.
const memoryStoreSweepInterval = time.Minute

// MemoryStore is an opt-in development store, mppx's Store.memory. It does
// not protect across processes or restarts; production replicas must share a
// persistent Store.
//
// As in mppx, a value written by Put or Update expires at its TTL, and a
// ReplayMarker expires at its own expires (the earlier of the two when both
// apply), so memory stays bounded by unexpired claims. PutIfAbsent keeps keys
// until they are deleted; PutIfAbsentUntil keeps them until its deadline.
type MemoryStore struct {
	mu        sync.Mutex
	values    map[string]string
	expiries  map[string]time.Time
	lastSweep time.Time
}

var (
	_ ExpiringStore = (*MemoryStore)(nil)
	_ AtomicStore   = (*MemoryStore)(nil)
	_ Claimer       = (*MemoryStore)(nil)
	_ ClaimReleaser = (*MemoryStore)(nil)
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

// Put stores a value, replacing any existing entry and its expiry, mppx's
// put. With options' TTL the value expires after it; a ReplayMarker also
// expires at its own expires.
func (s *MemoryStore) Put(_ context.Context, key, value string, options ...PutOptions) error {
	now := time.Now()
	expiresAt, expires, err := PutExpiry(now, options)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepExpiredLocked(now)
	s.writeLocked(key, value, expiresAt, expires)
	return nil
}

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

// Update atomically applies the Change fn computes from key's current value
// and returns its Result, mppx's AtomicStore.update, holding the store's lock
// across fn, so it never conflicts or retries. fn must not call the store.
// An expired entry is missing to fn; ChangeSet writes the value as Put
// without a TTL does.
func (s *MemoryStore) Update(_ context.Context, key string, fn UpdateFunc) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.evictExpiredLocked(key, now)
	current, ok := s.values[key]
	change, err := fn(current, ok)
	if err != nil {
		return nil, err
	}
	switch change.Op {
	case ChangeNoop:
	case ChangeSet:
		s.sweepExpiredLocked(now)
		s.writeLocked(key, change.Value, time.Time{}, false)
	case ChangeDelete:
		s.deleteLocked(key)
	default:
		return nil, fmt.Errorf("%w %d", ErrUnknownChangeOp, int(change.Op))
	}
	return change.Result, nil
}

// TryClaim stores the ReplayMarker for expires and owner at key under the
// store's lock when key is missing, expired or holds a lapsed marker, mppx's
// memory tryClaim. Call it through the package function TryClaim.
func (s *MemoryStore) TryClaim(ctx context.Context, key string, expires time.Time, owner ...string) (bool, error) {
	claimed, err := s.Update(ctx, key, ClaimUpdate(expires, owner...))
	if err != nil {
		return false, err
	}
	won, _ := claimed.(bool)
	return won, nil
}

// ReleaseClaim deletes key under the store's lock only while it holds a
// ReplayMarker whose owner is owner, mppx's memory releaseClaim. Call it
// through the package function ReleaseClaim.
func (s *MemoryStore) ReleaseClaim(ctx context.Context, key, owner string) error {
	_, err := s.Update(ctx, key, ReleaseUpdate(owner))
	return err
}

// Delete removes a value.
func (s *MemoryStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteLocked(key)
	return nil
}

// writeLocked stores value as mppx's memory set does: until expiresAt when
// expires is true, until the marker's expiry when value is a ReplayMarker
// (the earlier of the two), and otherwise forever.
func (s *MemoryStore) writeLocked(key, value string, expiresAt time.Time, expires bool) {
	if markerExpiry, isMarker := MarkerExpiry(value); isMarker && (!expires || markerExpiry.Before(expiresAt)) {
		expiresAt, expires = markerExpiry, true
	}
	if !expires {
		s.values[key] = value
		delete(s.expiries, key)
		return
	}
	s.setLocked(key, value, expiresAt)
}

// setLocked stores value until expiresAt.
func (s *MemoryStore) setLocked(key, value string, expiresAt time.Time) {
	if s.expiries == nil {
		s.expiries = map[string]time.Time{}
	}
	s.values[key] = value
	s.expiries[key] = expiresAt
}

// deleteLocked removes key and its expiry.
func (s *MemoryStore) deleteLocked(key string) {
	delete(s.values, key)
	delete(s.expiries, key)
}

// evictExpiredLocked drops key when its expiry has passed.
func (s *MemoryStore) evictExpiredLocked(key string, now time.Time) {
	if expiresAt, ok := s.expiries[key]; ok && !now.Before(expiresAt) {
		s.deleteLocked(key)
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
			s.deleteLocked(key)
		}
	}
}
