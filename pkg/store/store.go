// Package store is the key-value store interface every payment method shares,
// the Go form of mppx's Store module (src/Store.ts): a base Store whose Put
// takes mppx's optional TTL, the optional AtomicStore with an atomic Update
// returning a Change and its result, and the replay claim helpers TryClaim
// and ReleaseClaim built on Update.
//
// It imports no payment method, so any method (Tempo, Stripe and those that
// follow) can take one Store. MemoryStore is the in-process implementation;
// github.com/tempoxyz/mpp-go/pkg/tempo/redisstore and
// github.com/tempoxyz/mpp-go/pkg/tempo/sqlstore implement every interface here
// on Redis and SQL. pkg/tempo's Store, ExpiringStore, AtomicStore and
// MemoryStore are aliases of these types.
//
// Capabilities beyond Store are optional interfaces, as mppx's are optional
// members: callers that need one type-assert it, or require it in their
// signature.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Store is the base key-value store: mppx's Store with get, put and delete.
//
// Values are strings; callers choose the encoding (mppx's stores encode JSON).
// PutIfAbsent, which mppx's base Store lacks, is kept because the Tempo charge
// verifier calls it on every store; prefer TryClaim for new replay keys.
// Implementations must not let a PutIfAbsent key become reusable after a later
// expiry.
type Store interface {
	// Get loads a value, with ok false when key is missing or its entry has
	// expired (mppx's get returning null).
	Get(ctx context.Context, key string) (value string, ok bool, err error)
	// Put stores a value, replacing any existing entry and its expiry, mppx's
	// put(key, value, options). Without options, or with a zero
	// PutOptions.TTL, the value never expires. With a TTL, Get must report it
	// missing, Update must see it as missing, and PutIfAbsent and
	// PutIfAbsentUntil must treat the key as unused once it has expired; a
	// later Put or Update of the key replaces the value and its expiry.
	// Implementations resolve options with PutExpiry, which rejects a
	// negative TTL (storing nothing), as mppx rejects a ttlMs that is not
	// positive.
	Put(ctx context.Context, key, value string, options ...PutOptions) error
	// PutIfAbsent stores a value only when key is unused.
	PutIfAbsent(ctx context.Context, key, value string) (bool, error)
	// Delete removes a value.
	Delete(ctx context.Context, key string) error
}

// PutOptions configures Store.Put, mppx's PutOptions.
type PutOptions struct {
	// TTL is how long until the value expires, mppx's ttlMs. Zero, like an
	// absent ttlMs, stores a value that never expires; a negative TTL is an
	// error.
	TTL time.Duration
}

// PutExpiry resolves Store.Put's options into when the value expires,
// measured from now, with ok false for a value that never expires. It fails
// for a negative TTL or more than one PutOptions. Store implementations call
// it so every store validates options the same way.
func PutExpiry(now time.Time, options []PutOptions) (expiresAt time.Time, ok bool, err error) {
	switch len(options) {
	case 0:
		return time.Time{}, false, nil
	case 1:
	default:
		return time.Time{}, false, fmt.Errorf("store: Put takes at most one PutOptions, got %d", len(options))
	}
	ttl := options[0].TTL
	switch {
	case ttl == 0:
		return time.Time{}, false, nil
	case ttl < 0:
		return time.Time{}, false, fmt.Errorf("store: Put TTL must be a positive duration, got %s", ttl)
	}
	return now.Add(ttl), true, nil
}

// ExpiringStore is an optional extension of Store for replay keys that only
// need to outlive the credential they protect.
//
// The Tempo charge verifier calls PutIfAbsentUntil instead of PutIfAbsent only
// when configured with ExpireReplayKeys, passing a moment after which the
// credential behind key can no longer be accepted. Otherwise, and for stores
// that do not implement it, replay keys are kept forever with PutIfAbsent. A
// store that embeds MemoryStore, redisstore.Store or sqlstore.Store and
// overrides PutIfAbsent must also override PutIfAbsentUntil.
type ExpiringStore interface {
	Store
	// PutIfAbsentUntil atomically stores value only when key is unused or its
	// previous entry has expired, and keeps the entry until expiresAt. It must
	// return false, storing nothing, when expiresAt is not in the future. An
	// entry must never be dropped before expiresAt, and Get must report it as
	// missing once it has expired.
	PutIfAbsentUntil(ctx context.Context, key, value string, expiresAt time.Time) (bool, error)
}

// ChangeOp names the write an AtomicStore.Update callback asks for, the op of
// mppx's Store.Change.
type ChangeOp int

const (
	// ChangeNoop leaves the stored value unchanged (mppx's "noop").
	ChangeNoop ChangeOp = iota
	// ChangeSet writes Change.Value for the key (mppx's "set").
	ChangeSet
	// ChangeDelete removes the key (mppx's "delete").
	ChangeDelete
)

// String returns mppx's name for the op: "noop", "set" or "delete".
func (op ChangeOp) String() string {
	switch op {
	case ChangeNoop:
		return "noop"
	case ChangeSet:
		return "set"
	case ChangeDelete:
		return "delete"
	default:
		return fmt.Sprintf("ChangeOp(%d)", int(op))
	}
}

// Change describes the write an AtomicStore.Update callback asks for, mppx's
// Store.Change: an op, the value ChangeSet writes, and a result Update
// returns to its caller once the change commits. The zero Change is a
// ChangeNoop with a nil result.
//
// Go interface methods cannot be generic, so Result is an any; the package
// function Update returns it as a typed value.
type Change struct {
	// Op is the write to perform.
	Op ChangeOp
	// Value is the value ChangeSet writes; other ops ignore it.
	Value string
	// Result is what Update returns when this change is the one that
	// committed (mppx's result).
	Result any
}

// UpdateFunc computes an AtomicStore.Update's change from the key's current
// value, with ok false when the key is missing or its entry has expired
// (mppx's current of null). Implementations may call it more than once, so
// it must be fast and free of side effects, and must not call the store. A
// non-nil error ends the Update without writing and is returned as is.
type UpdateFunc func(current string, ok bool) (Change, error)

// DefaultUpdateMaxAttempts is how many times the redisstore and sqlstore
// Updates run their callback before failing with an *UpdateConflictError,
// the default maxAttempts of mppx's compare-and-swap stores.
const DefaultUpdateMaxAttempts = 32

// UpdateConflictError reports an AtomicStore.Update that gave up because
// other writers changed the key on every attempt. Its message is mppx's:
// <label> update of "<key>" conflicted <attempts> times.
type UpdateConflictError struct {
	// Label names the store, as in mppx ("SQL store", "Redis store").
	Label string
	// Key is the key the Update conflicted on.
	Key string
	// Attempts is how many times the callback ran.
	Attempts int
}

// Error returns mppx's conflict message.
func (e *UpdateConflictError) Error() string {
	return fmt.Sprintf("%s update of \"%s\" conflicted %d times.", e.Label, e.Key, e.Attempts)
}

// AtomicStore is an optional extension of Store with an atomic
// read-modify-write of one key, mppx's AtomicStore.update.
//
// Update reads key, calls fn with its current value and applies the Change fn
// returns only if no other writer changed key in between, then returns the
// Change's Result. Stores that commit with a compare-and-swap (redisstore,
// sqlstore) read again and call fn again when another writer won, after a
// jittered backoff of up to min(2^attempt, 200) milliseconds, and fail with
// an *UpdateConflictError after DefaultUpdateMaxAttempts attempts. MemoryStore
// holds its lock across fn and never retries.
//
// An entry whose expiry has passed is missing to fn (ok is false). ChangeSet
// writes the value as Put without a TTL does, replacing any expiry;
// ChangeDelete removes the entry, expiring or not. Concurrent Updates of one
// key never lose a write.
type AtomicStore interface {
	Store
	// Update atomically applies the Change fn computes from key's current
	// value and returns its Result. It returns fn's error, a store error, or
	// an *UpdateConflictError.
	Update(ctx context.Context, key string, fn UpdateFunc) (any, error)
}

// Update runs s.Update and returns the committed Change's Result as an R,
// mppx's update<result>. A nil Result returns R's zero value; a Result of
// another type is an error.
func Update[R any](ctx context.Context, s AtomicStore, key string, fn UpdateFunc) (R, error) {
	var zero R
	result, err := s.Update(ctx, key, fn)
	if err != nil || result == nil {
		return zero, err
	}
	typed, ok := result.(R)
	if !ok {
		return zero, fmt.Errorf("store: Update result is %T, not %T", result, zero)
	}
	return typed, nil
}

// ErrUnknownChangeOp reports an Update callback that returned a Change whose
// Op is not ChangeNoop, ChangeSet or ChangeDelete.
var ErrUnknownChangeOp = errors.New("store: unknown change op")
