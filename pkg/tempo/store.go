package tempo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Store is the minimal replay-protection contract used by the Tempo charge verifier.
//
// Unlike the verifier-specific helpers elsewhere in this package, Store stays
// close to common key-value backends so in-memory, Redis, and SQL-backed
// implementations can all satisfy the same interface. Implementations must not
// allow PutIfAbsent replay keys to become reusable after later expiry.
type Store interface {
	// Get loads a replay-protection value.
	Get(ctx context.Context, key string) (value string, ok bool, err error)
	// Put stores a replay-protection value, replacing any existing entry.
	Put(ctx context.Context, key, value string) error
	// PutIfAbsent stores a replay-protection value only when the key is unused.
	PutIfAbsent(ctx context.Context, key, value string) (bool, error)
	// Delete removes a replay-protection value.
	Delete(ctx context.Context, key string) error
}

// ExpiringStore is an optional extension of Store for replay keys that only
// need to outlive the credential they protect, like mppx's Store.tryClaim with
// a ReplayMarker expiry.
//
// The Tempo charge verifier calls PutIfAbsentUntil instead of PutIfAbsent only
// when configured with ExpireReplayKeys, passing a moment after which the
// credential behind key can no longer be accepted. Otherwise, and for stores
// that do not implement it, replay keys are kept forever with PutIfAbsent. A
// store that embeds MemoryStore or redisstore.Store and overrides PutIfAbsent must
// also override PutIfAbsentUntil before enabling ExpireReplayKeys.
type ExpiringStore interface {
	Store
	// PutIfAbsentUntil atomically stores value only when key is unused or its
	// previous entry has expired, and keeps the entry until expiresAt. It must
	// return false, storing nothing, when expiresAt is not in the future. An
	// entry must never be dropped before expiresAt, and Get must report it as
	// missing once it has expired.
	PutIfAbsentUntil(ctx context.Context, key, value string, expiresAt time.Time) (bool, error)
}

// ChangeOp names the write an AtomicStore.Update callback asks for, like the
// op of mppx's Store.Change.
type ChangeOp int

const (
	// ChangeNoop leaves the stored value unchanged (mppx's "noop").
	ChangeNoop ChangeOp = iota
	// ChangeSet writes Change.Value for the key (mppx's "set").
	ChangeSet
	// ChangeDelete removes the key (mppx's "delete").
	ChangeDelete
)

// Change describes the write an AtomicStore.Update callback asks for, like
// mppx's Store.Change. The zero Change is a ChangeNoop. Callbacks return
// their result, mppx's Change.result, through a variable they close over.
type Change struct {
	// Op is the write to perform.
	Op ChangeOp
	// Value is the value ChangeSet writes; other ops ignore it.
	Value string
}

// UpdateFunc computes an AtomicStore.Update's change from the key's current
// value, with ok false when the key is missing or its entry has expired.
// Implementations may call it more than once, so it must be fast and free of
// side effects other than recording its result, and must not call the store.
// A non-nil error ends the Update without writing and is returned as is.
type UpdateFunc func(current string, ok bool) (Change, error)

// DefaultUpdateMaxAttempts is how many times the redisstore and sqlstore
// Updates run their callback before failing with ErrUpdateConflict, the
// default maxAttempts of mppx's compare-and-swap stores.
const DefaultUpdateMaxAttempts = 32

// ErrUpdateConflict reports an AtomicStore.Update that gave up because other
// writers changed the key on every attempt.
var ErrUpdateConflict = errors.New("tempo: store update conflicted")

// AtomicStore is an optional extension of Store with an atomic
// read-modify-write of one key, like mppx's AtomicStore.update.
//
// Update reads key, calls fn with its current value and applies the Change fn
// returns only if no other writer changed key in between. Stores that commit
// with a compare-and-swap (redisstore, sqlstore) read again and call fn again
// when another writer won, after a short jittered backoff, and fail with an
// error wrapping ErrUpdateConflict after DefaultUpdateMaxAttempts attempts.
// MemoryStore holds its lock across fn and never retries.
//
// An entry stored with PutIfAbsentUntil whose expiry has passed is missing to
// fn (ok is false). ChangeSet writes the value as Put does, replacing any
// expiry; ChangeDelete removes the entry, expiring or not. Concurrent Updates
// of one key never lose a write.
type AtomicStore interface {
	Store
	// Update atomically applies the Change fn computes from key's current
	// value. It returns fn's error, a store error, or an error wrapping
	// ErrUpdateConflict.
	Update(ctx context.Context, key string, fn UpdateFunc) error
}

// memoryStoreSweepInterval bounds how often MemoryStore scans for expired
// entries that were never read again.
const memoryStoreSweepInterval = time.Minute

// MemoryStore is an opt-in development replay store. It does not protect across
// processes or restarts; production replicas must share a persistent Store.
// PutIfAbsent keeps keys until they are deleted; only keys stored with
// PutIfAbsentUntil expire.
type MemoryStore struct {
	mu        sync.Mutex
	values    map[string]string
	expiries  map[string]time.Time
	lastSweep time.Time
}

var (
	_ ExpiringStore = (*MemoryStore)(nil)
	_ AtomicStore   = (*MemoryStore)(nil)
)

// NewMemoryStore constructs an in-memory replay-protection store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{values: map[string]string{}}
}

// Get loads a replay-protection value.
func (s *MemoryStore) Get(_ context.Context, key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictExpiredLocked(key, time.Now())
	value, ok := s.values[key]
	return value, ok, nil
}

// Put stores a replay-protection value, replacing any existing entry.
func (s *MemoryStore) Put(_ context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = value
	delete(s.expiries, key)
	return nil
}

// PutIfAbsent stores a replay-protection value only when the key is unused.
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

// PutIfAbsentUntil stores a replay-protection value only when the key is
// unused or expired, and keeps it until expiresAt. It stores nothing and
// returns false when expiresAt is not in the future.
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
	if s.expiries == nil {
		s.expiries = map[string]time.Time{}
	}
	s.values[key] = value
	s.expiries[key] = expiresAt
	return true, nil
}

// Update atomically applies the Change fn computes from key's current value,
// holding the store's lock across fn, so it never conflicts or retries. fn
// must not call the store. An expired entry is missing to fn; ChangeSet
// writes a value that never expires, as Put does.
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
		return fmt.Errorf("tempo: unknown store change op %d", change.Op)
	}
	return nil
}

// Delete removes a replay-protection value.
func (s *MemoryStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, key)
	delete(s.expiries, key)
	return nil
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

// ChargeStoreKey normalizes a replay-protection key for a Tempo transaction hash.
func ChargeStoreKey(hash string) string {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if !strings.HasPrefix(hash, "0x") {
		hash = "0x" + hash
	}
	return ReplayKeyPrefix + hash
}

// ChargeSponsoredTransactionStoreKey normalizes a replay-protection key for a
// sponsored Tempo transaction awaiting co-signature, keyed by the keccak256
// hash of the verified payer and canonical sender signing payload.
func ChargeSponsoredTransactionStoreKey(hash string) string {
	return ReplayKeyPrefix + "sponsor:" + strings.ToLower(hash)
}

// ChargeProofStoreKey normalizes a replay-protection key for a Tempo proof credential.
func ChargeProofStoreKey(challengeID string) string {
	return ReplayKeyPrefix + "proof:" + challengeID
}

// ChargeZoneWithdrawalStoreKey normalizes a replay-protection key for a Zone
// withdrawal that paid a charge, keyed by the Zone's Tempo portal address and
// the withdrawal's sender tag, as mppx's mppx:charge:zone:<portal>:<senderTag>.
func ChargeZoneWithdrawalStoreKey(portal, senderTag string) string {
	return ReplayKeyPrefix + "zone:" + strings.ToLower(portal) + ":" + strings.ToLower(senderTag)
}
