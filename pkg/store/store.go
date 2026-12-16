// Package store is the key-value store interface every payment method shares,
// the Go form of mppx's Store module (src/Store.ts): a base Store, the optional
// AtomicStore with an atomic Update, values that expire (Put with
// PutOptions.TTL, mppx's put with ttlMs), and the replay claim helpers
// TryClaim and ReleaseClaim built on Update.
//
// It imports no payment method, so any method (Tempo, Stripe and those that
// follow) can take one Store. MemoryStore is the in-process implementation;
// github.com/tempoxyz/mpp-go/pkg/tempo/redisstore and
// github.com/tempoxyz/mpp-go/pkg/tempo/sqlstore implement every interface here
// on Redis and SQL. pkg/tempo's Store, ExpiringStore, AtomicStore and
// MemoryStore are aliases of these types.
//
// Capabilities beyond Store are optional interfaces, so a custom Store keeps
// compiling as this package grows: callers that need one type-assert it, or
// require it in their signature.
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
// PutIfAbsent, which mppx's base Store lacks, is kept because every Store the
// Tempo charge verifier accepts has always provided it; prefer TryClaim for
// new replay keys. Implementations must not let a PutIfAbsent key become
// reusable after a later expiry.
type Store interface {
	// Get loads a value, with ok false when key is missing or its entry has
	// expired (mppx's get returning null).
	Get(ctx context.Context, key string) (value string, ok bool, err error)
	// Put stores a value that never expires, replacing any existing entry and
	// its expiry (mppx's put without ttlMs). Use the package function Put to
	// store a value with a TTL.
	Put(ctx context.Context, key, value string) error
	// PutIfAbsent stores a value only when key is unused.
	PutIfAbsent(ctx context.Context, key, value string) (bool, error)
	// Delete removes a value.
	Delete(ctx context.Context, key string) error
}

// ExpiringStore is an optional extension of Store for replay keys that only
// need to outlive the credential they protect. TryClaim uses PutIfAbsentUntil
// as its single-operation fast path, mppx's AtomicStore.tryClaim.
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

// ExpiringPutStore is an optional extension of Store whose values can expire,
// mppx's put with ttlMs. Call it through the package function Put with
// PutOptions.TTL, which validates the TTL the way mppx does; PutUntil takes
// the absolute deadline, like PutIfAbsentUntil.
//
// A store that embeds MemoryStore, redisstore.Store or sqlstore.Store and
// overrides Put must also override PutUntil.
type ExpiringPutStore interface {
	Store
	// PutUntil stores value, replacing any existing entry and its expiry, and
	// keeps it until expiresAt: Get must report it as missing, Update must
	// see it as missing, and PutIfAbsent and PutIfAbsentUntil must treat the
	// key as unused, once it has expired. It returns an error, storing
	// nothing, when expiresAt is not in the future. A later Put, PutUntil or
	// Update of the key replaces the value and its expiry.
	PutUntil(ctx context.Context, key, value string, expiresAt time.Time) error
}

// PutOptions configures Put, like mppx's PutOptions.
type PutOptions struct {
	// TTL is how long until the value expires, mppx's ttlMs: positive, or
	// zero for a value that never expires.
	TTL time.Duration
}

// ErrExpiryUnsupported reports a Put with a TTL to a Store that does not
// implement ExpiringPutStore.
var ErrExpiryUnsupported = errors.New("store: store does not support values that expire")

// Put stores value at key, mppx's store.put(key, value, options). Without a
// TTL it calls s.Put, so the value never expires. With options.TTL it calls
// PutUntil with a deadline TTL from now, so reads return missing once it
// expires; it fails with an error wrapping ErrExpiryUnsupported when s is
// not an ExpiringPutStore, and stores nothing when the TTL is negative (mppx
// rejects a ttlMs that is not positive). A later Put or Update of the key
// replaces the value and its expiry.
func Put(ctx context.Context, s Store, key, value string, options PutOptions) error {
	switch {
	case options.TTL == 0:
		return s.Put(ctx, key, value)
	case options.TTL < 0:
		return fmt.Errorf("store: Put TTL must be positive, got %s", options.TTL)
	}
	expiring, ok := s.(ExpiringPutStore)
	if !ok {
		return fmt.Errorf("store: Put with a TTL to %T: %w", s, ErrExpiryUnsupported)
	}
	return expiring.PutUntil(ctx, key, value, time.Now().Add(options.TTL))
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

// Change describes the write an AtomicStore.Update callback asks for, mppx's
// Store.Change. The zero Change is a ChangeNoop.
//
// mppx's Change also carries a result that update returns. Go interface
// methods cannot be generic, so callbacks return their result through a
// variable they close over; since a callback may run more than once, the last
// call's result is the one that committed.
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
var ErrUpdateConflict = errors.New("store: update conflicted")

// AtomicStore is an optional extension of Store with an atomic
// read-modify-write of one key, mppx's AtomicStore.update.
//
// Update reads key, calls fn with its current value and applies the Change fn
// returns only if no other writer changed key in between. Stores that commit
// with a compare-and-swap (redisstore, sqlstore) read again and call fn again
// when another writer won, after a short jittered backoff, and fail with an
// error wrapping ErrUpdateConflict after DefaultUpdateMaxAttempts attempts.
// MemoryStore holds its lock across fn and never retries.
//
// An entry whose expiry has passed is missing to fn (ok is false). ChangeSet
// writes the value as Put does, replacing any expiry; ChangeDelete removes
// the entry, expiring or not. Concurrent Updates of one key never lose a
// write.
type AtomicStore interface {
	Store
	// Update atomically applies the Change fn computes from key's current
	// value. It returns fn's error, a store error, or an error wrapping
	// ErrUpdateConflict.
	Update(ctx context.Context, key string, fn UpdateFunc) error
}
