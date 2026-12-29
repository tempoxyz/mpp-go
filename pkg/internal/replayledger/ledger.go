package replayledger

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/store"
)

// Key names one replay claim: the namespace a payment method keeps its claims
// in and the identifier within it. A Key is stored at Namespace+ID, so a
// method's existing key format is its namespace plus the identifier it
// already used.
type Key struct {
	// Namespace is the key prefix, such as "mppx:charge:proof:".
	Namespace string
	// ID is the normalized identifier (a transaction hash, a challenge ID).
	ID string
}

// String returns the Store key.
func (k Key) String() string { return k.Namespace + k.ID }

// Unowned is the owner of a claim no attempt can release.
const Unowned = ""

// ClaimResult is the answer to a claim.
type ClaimResult uint8

const (
	// Claimed means this call recorded the key.
	Claimed ClaimResult = iota + 1
	// Already means the key is held: by an unexpired claim, by any other value
	// a release before the ledger wrote there, or because expiresAt is not in
	// the future.
	Already
)

// Ledger records first use of replay keys in a store.AtomicStore.
type Ledger struct {
	store store.AtomicStore
}

// New returns a Ledger over s.
func New(s store.AtomicStore) *Ledger { return &Ledger{store: s} }

// Claim atomically records key until expiresAt, with owner when it is not
// Unowned, as store.TryClaim does: the value is mppx's ReplayMarker JSON, and
// a value that is not a lapsed ReplayMarker, such as a key an earlier release
// wrote with PutIfAbsent, keeps blocking the claim. A store error is returned
// as is; the claim may or may not have been written.
func (l *Ledger) Claim(ctx context.Context, key Key, owner string, expiresAt time.Time) (ClaimResult, error) {
	var owners []string
	if owner != Unowned {
		owners = []string{owner}
	}
	claimed, err := store.TryClaim(ctx, l.store, key.String(), expiresAt, owners...)
	if err != nil {
		return 0, err
	}
	if !claimed {
		return Already, nil
	}
	return Claimed, nil
}

// Release deletes key's claim only while owner owns it. An unowned claim, and
// another owner's, stay.
func (l *Ledger) Release(ctx context.Context, key Key, owner string) error {
	if owner == Unowned {
		return nil
	}
	return store.ReleaseClaim(ctx, l.store, key.String(), owner)
}

// Used reports whether key holds a value that would refuse a claim: any value
// except a replay marker whose expiry has passed. It reads without claiming,
// so a method can answer a replay before checks that depend on chain state or
// signatures.
func (l *Ledger) Used(ctx context.Context, key Key) (bool, error) {
	value, exists, err := l.store.Get(ctx, key.String())
	if err != nil || !exists {
		return false, err
	}
	if expiresAt, isMarker := store.MarkerExpiry(value); isMarker && !expiresAt.After(time.Now()) {
		return false, nil
	}
	return true, nil
}

// Outcome is how a settlement attempt ended.
type Outcome uint8

const (
	// Pending means the attempt has not ended: Release still frees its claims.
	Pending Outcome = iota
	// Committed means the credential is spent: the payment settled, or can
	// never settle (a reverted transaction). Claims stay until they expire.
	Committed
	// Unknown means the payment may or may not have settled. Claims stay, for
	// recovery, and the attempt never releases them: releasing could let the
	// credential pay twice.
	Unknown
	// Failed means nothing was consumed: the claims were released.
	Failed
)

func (o Outcome) String() string {
	switch o {
	case Pending:
		return "pending"
	case Committed:
		return "committed"
	case Unknown:
		return "unknown"
	case Failed:
		return "failed"
	default:
		return fmt.Sprintf("outcome(%d)", uint8(o))
	}
}

// Attempt is the claims of one settlement attempt, all owned by one random
// owner so that releasing them never frees a claim another attempt made. It
// ends once: the first Commit, MarkUnknown or Release decides, and a later
// call changes nothing.
type Attempt struct {
	ledger *Ledger
	owner  string

	mu      sync.Mutex
	keys    []Key
	outcome Outcome
}

// Begin starts an Attempt with a new random owner.
func (l *Ledger) Begin() (*Attempt, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("replay ledger: generate claim owner: %w", err)
	}
	return l.BeginAs(hex.EncodeToString(b[:])), nil
}

// BeginAs starts an Attempt owned by owner, which must be unique per attempt
// and not Unowned. Begin is the usual way.
func (l *Ledger) BeginAs(owner string) *Attempt {
	return &Attempt{ledger: l, owner: owner}
}

// Owner returns the attempt's claim owner.
func (a *Attempt) Owner() string { return a.owner }

// Outcome returns how the attempt ended, Pending until it did.
func (a *Attempt) Outcome() Outcome {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.outcome
}

// Claim claims key for the attempt, and remembers it when Claimed so that
// Release can free it.
func (a *Attempt) Claim(ctx context.Context, key Key, expiresAt time.Time) (ClaimResult, error) {
	result, err := a.ledger.Claim(ctx, key, a.owner, expiresAt)
	if err != nil || result != Claimed {
		return result, err
	}
	a.mu.Lock()
	a.keys = append(a.keys, key)
	a.mu.Unlock()
	return result, nil
}

// Commit ends the attempt with Committed: its claims stay.
func (a *Attempt) Commit() { a.end(Committed) }

// MarkUnknown ends the attempt with Unknown: its claims stay for recovery and
// Release frees none of them.
func (a *Attempt) MarkUnknown() { a.end(Unknown) }

func (a *Attempt) end(outcome Outcome) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.outcome == Pending {
		a.outcome = outcome
	}
}

// Release ends a Pending attempt with Failed and releases every claim it
// made, each only while the attempt still owns it. After Commit or
// MarkUnknown it releases nothing, so an outcome that kept the claims keeps
// them. Every claim is tried; the errors are joined.
func (a *Attempt) Release(ctx context.Context) error {
	a.mu.Lock()
	if a.outcome != Pending {
		a.mu.Unlock()
		return nil
	}
	a.outcome = Failed
	keys := a.keys
	a.mu.Unlock()
	var errs []error
	for _, key := range keys {
		if err := a.ledger.Release(ctx, key, a.owner); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
