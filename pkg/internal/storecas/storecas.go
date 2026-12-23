// Package storecas runs a store.AtomicStore Update on a store that commits
// with a compare-and-swap, as mppx's compareAndSwap does for its SQL and
// Durable Object stores.
package storecas

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/store"
)

// Read loads key's current value, with ok false when it is missing or
// expired.
type Read func(ctx context.Context) (current string, ok bool, err error)

// Swap applies change only if key still holds current (or, when ok is false,
// still has no live entry), and reports whether it did.
type Swap func(ctx context.Context, current string, ok bool, change store.Change) (applied bool, err error)

// maxBackoff caps the jittered wait between attempts, as in mppx.
const maxBackoff = 200 * time.Millisecond

// Update runs fn on the value read returns, commits its change with swap and
// returns the change's Result. When another writer won, it waits a jittered
// backoff (a random duration below min(2^(attempt+1), 200) milliseconds, as
// in mppx), reads again and calls fn again, up to maxAttempts times
// (store.DefaultUpdateMaxAttempts when not positive), then fails with a
// *store.UpdateConflictError labeled label. A ChangeNoop returns its Result
// without writing.
func Update(ctx context.Context, label, key string, maxAttempts int, read Read, swap Swap, fn store.UpdateFunc) (any, error) {
	if maxAttempts < 1 {
		maxAttempts = store.DefaultUpdateMaxAttempts
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		current, ok, err := read(ctx)
		if err != nil {
			return nil, err
		}
		change, err := fn(current, ok)
		if err != nil {
			return nil, err
		}
		switch change.Op {
		case store.ChangeNoop:
			return change.Result, nil
		case store.ChangeSet, store.ChangeDelete:
		default:
			return nil, fmt.Errorf("%w %d", store.ErrUnknownChangeOp, int(change.Op))
		}
		applied, err := swap(ctx, current, ok, change)
		if err != nil {
			return nil, err
		}
		if applied {
			return change.Result, nil
		}
		if attempt+1 == maxAttempts {
			break
		}
		timer := time.NewTimer(rand.N(backoff(attempt))) //nolint:gosec // G404: backoff jitter, not a secret
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, &store.UpdateConflictError{Label: label, Key: key, Attempts: maxAttempts}
}

// backoff is the bound of the wait after a lost attempt: min(2^(attempt+1),
// 200) milliseconds, computed without overflowing for any attempt.
func backoff(attempt int) time.Duration {
	if attempt >= 7 { // 2^8 ms already exceeds the cap.
		return maxBackoff
	}
	return min(time.Duration(1)<<(attempt+1)*time.Millisecond, maxBackoff)
}
