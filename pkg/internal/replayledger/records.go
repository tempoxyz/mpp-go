package replayledger

import (
	"context"
	"log/slog"
	"time"

	"github.com/tempoxyz/mpp-go/internal/expiring"
	"github.com/tempoxyz/mpp-go/pkg/store"
)

// State is where a leased record is in its life.
type State uint8

const (
	// StateReserved is a claim held by one request, owner and lease set,
	// until the lease runs out.
	StateReserved State = iota + 1
	// StatePending is a claim whose outcome is unknown: no request holds it,
	// and the next request for the same key recovers it.
	StatePending
	// StateServed is a settled claim, final: nothing moves a record out of it.
	StateServed
)

// Entry is one leased record. D is the method's own data kept with it.
type Entry[D any] struct {
	State State
	// Owner and Lease are set only for a StateReserved entry.
	Owner string
	Lease time.Time
	// Expires is when the record stops counting.
	Expires time.Time
	Data    D
}

// Codec reads and writes a method's record shape.
type Codec[D any] interface {
	// Encode returns the stored value of e.
	Encode(e Entry[D]) string
	// Decode returns the entry value holds, and false when value is not one of
	// the method's records or has expired at now.
	Decode(value string, now time.Time) (Entry[D], bool)
}

// Records is the ledger of a method whose claims are leased records: Stripe's
// charge records, mppx's reserved, pending and served.
type Records[D any] struct {
	store store.AtomicStore
	codec Codec[D]
}

// NewRecords returns the records of codec in s.
func NewRecords[D any](s store.AtomicStore, codec Codec[D]) *Records[D] {
	return &Records[D]{store: s, codec: codec}
}

// Disposition is the answer to Reserve.
type Disposition uint8

const (
	// Reserved is a fresh reservation owned by the caller.
	Reserved Disposition = iota + 1
	// Recovering is a record an earlier request left with an unknown outcome
	// (or whose lease ran out, which then becomes pending): the caller may
	// resolve it, with the entry's data.
	Recovering
	// AlreadyServed is a claim that settled: the credential is a replay.
	AlreadyServed
	// InFlight is a claim another request holds under a live lease.
	InFlight
)

type reserveResult[D any] struct {
	entry       Entry[D]
	disposition Disposition
}

// Reserve claims key for owner until lease, in one store.Update. A missing or
// expired record is reserved with expires and data, or answered as InFlight
// when expires has already passed. A reservation whose lease
// ran out (its request crashed, or could not record a success) becomes
// pending and is returned as Recovering, as does a pending record; a served
// one is AlreadyServed and a live reservation InFlight. The returned entry is
// the record this call wrote or read.
func (r *Records[D]) Reserve(ctx context.Context, key, owner string, lease, expires time.Time, data D) (Entry[D], Disposition, error) {
	result, err := store.Update[reserveResult[D]](ctx, r.store, key, func(current string, _ bool) (store.Change, error) {
		now := time.Now()
		entry, live := r.codec.Decode(current, now)
		switch {
		case !live && expires.UnixMilli() <= now.UnixMilli():
			// A deadline that passed before the write grants nothing, as a
			// marker claim. Records store milliseconds, so one later in the
			// current millisecond would be written already expired.
			return store.Change{Result: reserveResult[D]{disposition: InFlight}}, nil
		case !live:
			reserved := Entry[D]{State: StateReserved, Owner: owner, Lease: lease, Expires: expires, Data: data}
			return store.Change{
				Op:     store.ChangeSet,
				Value:  r.codec.Encode(reserved),
				Result: reserveResult[D]{entry: reserved, disposition: Reserved},
			}, nil
		case entry.State == StateReserved && entry.Lease.UnixMilli() <= now.UnixMilli():
			lapsed := Entry[D]{State: StatePending, Expires: entry.Expires, Data: entry.Data}
			return store.Change{
				Op:     store.ChangeSet,
				Value:  r.codec.Encode(lapsed),
				Result: reserveResult[D]{entry: lapsed, disposition: Recovering},
			}, nil
		case entry.State == StatePending:
			return store.Change{Result: reserveResult[D]{entry: entry, disposition: Recovering}}, nil
		case entry.State == StateServed:
			return store.Change{Result: reserveResult[D]{entry: entry, disposition: AlreadyServed}}, nil
		default:
			return store.Change{Result: reserveResult[D]{entry: entry, disposition: InFlight}}, nil
		}
	})
	return result.entry, result.disposition, err
}

// Release deletes key's record once the method knows nothing was charged: the
// reservation owner holds, when owner is set, or, when it is Unowned, the
// pending record being recovered. Errors are ignored: a record left behind
// lapses with its lease.
func (r *Records[D]) Release(ctx context.Context, key, owner string) {
	_, _ = r.store.Update(ctx, key, func(current string, _ bool) (store.Change, error) {
		entry, live := r.codec.Decode(current, time.Now())
		mine := entry.State == StatePending
		if owner != Unowned {
			mine = entry.State == StateReserved && entry.Owner == owner
		}
		if live && mine {
			return store.Change{Op: store.ChangeDelete}, nil
		}
		return store.Change{}, nil
	})
}

// MarkUnknown records that key's charge may have happened, in one
// store.Update, so the same credential sent again recovers it: the record
// becomes pending, keeping the claim instead of releasing it. next returns the
// pending entry from the live record (live is false when none is); a served
// record is left as it is. It returns the pending record's expiry, or the
// zero time when nothing was written.
func (r *Records[D]) MarkUnknown(ctx context.Context, key string, next func(current Entry[D], live bool) Entry[D]) (time.Time, error) {
	return store.Update[time.Time](ctx, r.store, key, func(current string, _ bool) (store.Change, error) {
		entry, live := r.codec.Decode(current, time.Now())
		if live && entry.State == StateServed {
			return store.Change{}, nil
		}
		pending := next(entry, live)
		pending.State, pending.Owner, pending.Lease = StatePending, "", time.Time{}
		return store.Change{
			Op:     store.ChangeSet,
			Value:  r.codec.Encode(pending),
			Result: time.UnixMilli(pending.Expires.UnixMilli()),
		}, nil
	})
}

// Commit serves key's record once, in one store.Update, and reports whether
// this call did: false means it was already served, so this is a replay. The
// served record then gets its expiry in the Store's backend so the Store can
// reclaim it; a failure there is logged only, as served is final.
func (r *Records[D]) Commit(ctx context.Context, key string, expires time.Time) (bool, error) {
	var zero D
	served := r.codec.Encode(Entry[D]{State: StateServed, Expires: expires, Data: zero})
	claimed, err := store.Update[bool](ctx, r.store, key, func(current string, _ bool) (store.Change, error) {
		if entry, live := r.codec.Decode(current, time.Now()); live && entry.State == StateServed {
			return store.Change{Result: false}, nil
		}
		return store.Change{Op: store.ChangeSet, Value: served, Result: true}, nil
	})
	if err != nil || !claimed {
		return claimed, err
	}
	if ttl := time.Until(expires); ttl > 0 {
		if err := r.store.Put(expiring.WithOwnExpiry(ctx), key, served, store.PutOptions{TTL: ttl}); err != nil {
			slog.Error("mpp: replay ledger record failed", "error", err)
		}
	}
	return true, nil
}

// DropAfter deletes key's record once it expires, only if it is still a
// record that no longer counts, for a Store that does not expire entries
// itself.
func (r *Records[D]) DropAfter(key string, expires time.Time) {
	time.AfterFunc(time.Until(expires)+time.Millisecond, func() {
		_, _ = r.store.Update(context.Background(), key, func(current string, ok bool) (store.Change, error) {
			if _, live := r.codec.Decode(current, time.Now()); ok && !live {
				return store.Change{Op: store.ChangeDelete}, nil
			}
			return store.Change{}, nil
		})
	})
}
