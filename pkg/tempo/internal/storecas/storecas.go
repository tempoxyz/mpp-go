// Package storecas runs a tempo.AtomicStore Update on a store that commits
// with a compare-and-swap, as mppx's compareAndSwap does for its SQL and
// Durable Object stores.
package storecas

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// Read loads key's current value, with ok false when it is missing or
// expired.
type Read func(ctx context.Context) (current string, ok bool, err error)

// Swap applies change only if key still holds current (or, when ok is false,
// still has no live entry), and reports whether it did.
type Swap func(ctx context.Context, current string, ok bool, change tempo.Change) (applied bool, err error)

// Update runs fn on the value read returns and commits its change with swap.
// When another writer won, it waits a jittered backoff (up to
// min(2^attempt, 200) milliseconds, as in mppx), reads again and calls fn
// again, up to maxAttempts times, then fails with an error wrapping
// tempo.ErrUpdateConflict. A ChangeNoop returns without writing.
func Update(ctx context.Context, label, key string, maxAttempts int, read Read, swap Swap, fn tempo.UpdateFunc) error {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		current, ok, err := read(ctx)
		if err != nil {
			return err
		}
		change, err := fn(current, ok)
		if err != nil {
			return err
		}
		switch change.Op {
		case tempo.ChangeNoop:
			return nil
		case tempo.ChangeSet, tempo.ChangeDelete:
		default:
			return fmt.Errorf("%s: unknown store change op %d", label, change.Op)
		}
		applied, err := swap(ctx, current, ok, change)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
		if attempt+1 == maxAttempts {
			break
		}
		limit := min(time.Duration(1)<<(attempt+1)*time.Millisecond, 200*time.Millisecond)
		timer := time.NewTimer(rand.N(limit))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return fmt.Errorf("%s: update of %q conflicted %d times: %w", label, key, maxAttempts, tempo.ErrUpdateConflict)
}
