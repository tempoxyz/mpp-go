package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// ReplayMarkerType is the type of the replay marker TryClaim stores, mppx's
// ReplayMarker type "mppx:replay".
const ReplayMarkerType = "mppx:replay"

// ReplayMarker is the value TryClaim stores at a claimed key, mppx's
// ReplayMarker, encoded as the same JSON
// ({"expires":<Unix ms>,"owner":"…","type":"mppx:replay"}, with owner only
// for an owned claim), so mppx and mpp-go servers sharing a backend read each
// other's claims.
type ReplayMarker struct {
	// Expires is when the claim lapses, in Unix milliseconds.
	Expires int64 `json:"expires"`
	// Owner identifies the attempt ReleaseClaim lets release the claim; nil
	// for an unowned claim. Any string, including "", is an owner.
	Owner *string `json:"owner,omitempty"`
	// Type is always ReplayMarkerType.
	Type string `json:"type"`
}

// NewReplayMarker returns the JSON of the ReplayMarker that claims a key
// until expires, with owner when one is given, as TryClaim stores it.
// Expires is rounded up to whole milliseconds, so the claim never lapses
// before expires.
func NewReplayMarker(expires time.Time, owner ...string) (string, error) {
	marker := ReplayMarker{Expires: ceilMillis(expires), Type: ReplayMarkerType}
	switch len(owner) {
	case 0:
	case 1:
		marker.Owner = &owner[0]
	default:
		return "", errTooManyOwners
	}
	value, err := json.Marshal(marker)
	return string(value), err
}

// Claimer is an optional extension of AtomicStore with a single-operation
// replay claim, mppx's AtomicActions.tryClaim. TryClaim uses it instead of
// Update when s implements it. A store that implements Claimer must also
// implement ClaimReleaser before callers make owned claims: TryClaim with an
// owner fails with ErrOwnedClaimUnsupported otherwise, as mppx does.
type Claimer interface {
	// TryClaim atomically stores the ReplayMarker for expires and owner (at
	// most one) at key when key is missing, expired, or holds a
	// ReplayMarker whose expires has passed, and reports whether it did. It
	// must return false, storing nothing, when expires is not in the future
	// inside the atomic operation.
	TryClaim(ctx context.Context, key string, expires time.Time, owner ...string) (bool, error)
}

// ClaimReleaser is an optional extension of AtomicStore that releases an
// owned claim in one operation, mppx's AtomicActions.releaseClaim.
type ClaimReleaser interface {
	// ReleaseClaim atomically deletes key only while it holds a
	// ReplayMarker whose owner is owner.
	ReleaseClaim(ctx context.Context, key, owner string) error
}

// ErrOwnedClaimUnsupported reports an owned claim, or a release, on a store
// that implements Claimer but not ClaimReleaser, mppx's "Owned replay claims
// require a custom store with atomic releaseClaim support".
var ErrOwnedClaimUnsupported = errors.New("store: owned replay claims require a store with atomic ReleaseClaim support; migrate the store before use")

// errTooManyOwners reports more than one owner passed to TryClaim.
var errTooManyOwners = errors.New("store: a replay claim takes at most one owner")

// TryClaim atomically records the first use of a replay key through expires,
// mppx's tryClaim(store, key, expires, owner?).
//
// It returns true when this call recorded the key, and false when the key
// already holds an unexpired claim or any other value, or when expires is not
// in the future. Any value that is not a ReplayMarker blocks the claim until
// the store expires it, or forever when it has no expiry, so replay keys
// written by releases before TryClaim (with PutIfAbsent, as the replayed hash
// or challenge ID, kept forever, or until their deadline with
// PutIfAbsentUntil) stay claimed.
//
// The owner is optional, as in mppx: without one the claim is unowned; with
// one (any string, including "") ReleaseClaim with the same owner releases
// it. More than one owner is an error.
//
// When s implements Claimer (every store this SDK ships does), the claim is
// its single operation, mppx's optional tryClaim fast path. Otherwise it
// falls back to Update, as mppx does: an expired marker counts as unclaimed.
// The stored marker is mppx's ReplayMarker JSON.
func TryClaim(ctx context.Context, s AtomicStore, key string, expires time.Time, owner ...string) (bool, error) {
	if len(owner) > 1 {
		return false, errTooManyOwners
	}
	claimer, fast := s.(Claimer)
	if _, releases := s.(ClaimReleaser); len(owner) == 1 && fast && !releases {
		return false, ErrOwnedClaimUnsupported
	}
	if !expires.After(time.Now()) {
		return false, nil
	}
	if fast {
		claimed, err := claimer.TryClaim(ctx, key, expires, owner...)
		if err != nil {
			return false, err
		}
		return claimed && expires.After(time.Now()), nil
	}
	claimed, err := Update[bool](ctx, s, key, ClaimUpdate(expires, owner...))
	if err != nil {
		return false, err
	}
	return claimed && expires.After(time.Now()), nil
}

// ClaimUpdate is the UpdateFunc of TryClaim's Update fallback, mppx's: it
// sets the ReplayMarker for expires and owner when key is missing or holds a
// ReplayMarker whose expires has passed, with result true, and otherwise
// leaves key unchanged with result false. Stores implementing Claimer on top
// of their own Update can use it.
func ClaimUpdate(expires time.Time, owner ...string) UpdateFunc {
	value, markerErr := NewReplayMarker(expires, owner...)
	return func(current string, ok bool) (Change, error) {
		if markerErr != nil {
			return Change{}, markerErr
		}
		now := time.Now()
		if !expires.After(now) {
			return Change{Result: false}, nil
		}
		if ok {
			marker, isMarker := parseReplayMarker(current)
			if !isMarker || marker.expires > float64(now.UnixMilli()) {
				return Change{Result: false}, nil
			}
		}
		return Change{Op: ChangeSet, Value: value, Result: true}, nil
	}
}

// ReleaseClaim releases key's replay claim only while it belongs to owner,
// mppx's releaseClaim(store, key, owner). Any string, including "", is an
// owner. It deletes a ReplayMarker whose owner matches and leaves any other
// value, an unowned claim or another owner's claim in place.
//
// When s implements ClaimReleaser it is one ReleaseClaim; a store that
// implements Claimer but not ClaimReleaser fails with
// ErrOwnedClaimUnsupported, as in mppx; any other store releases in one
// Update.
func ReleaseClaim(ctx context.Context, s AtomicStore, key, owner string) error {
	if releaser, ok := s.(ClaimReleaser); ok {
		return releaser.ReleaseClaim(ctx, key, owner)
	}
	if _, ok := s.(Claimer); ok {
		return ErrOwnedClaimUnsupported
	}
	_, err := s.Update(ctx, key, ReleaseUpdate(owner))
	return err
}

// ReleaseUpdate is the UpdateFunc of ReleaseClaim's Update fallback: it
// deletes a ReplayMarker whose owner is owner and leaves anything else.
func ReleaseUpdate(owner string) UpdateFunc {
	return func(current string, ok bool) (Change, error) {
		if !ok {
			return Change{}, nil
		}
		if ownsClaim(current, owner) {
			return Change{Op: ChangeDelete}, nil
		}
		return Change{}, nil
	}
}

// ownsClaim reports whether value is a ReplayMarker whose owner is owner.
func ownsClaim(value, owner string) bool {
	marker, isMarker := parseReplayMarker(value)
	return isMarker && marker.owner != nil && *marker.owner == owner
}

// replayMarker is a decoded ReplayMarker, as loosely as mppx's
// isReplayMarker reads one: any number for expires.
type replayMarker struct {
	expires float64
	owner   *string
}

// parseReplayMarker decodes value as a ReplayMarker, reporting false for any
// other value.
func parseReplayMarker(value string) (replayMarker, bool) {
	var raw struct {
		Expires *float64 `json:"expires"`
		Owner   *string  `json:"owner"`
		Type    *string  `json:"type"`
	}
	if err := json.Unmarshal([]byte(value), &raw); err != nil {
		return replayMarker{}, false
	}
	if raw.Expires == nil || raw.Type == nil || *raw.Type != ReplayMarkerType {
		return replayMarker{}, false
	}
	return replayMarker{expires: *raw.Expires, owner: raw.Owner}, true
}

// MarkerExpiry reports when value expires if it is a ReplayMarker, mppx's
// expiry of a stored replay marker: mppx's memory store drops a marker at
// that moment, and its SQL store mirrors it in the expires column.
func MarkerExpiry(value string) (time.Time, bool) {
	marker, ok := parseReplayMarker(value)
	if !ok {
		return time.Time{}, false
	}
	// Clamp to ±9e15 ms (past JavaScript's largest Date), so absurd
	// expiries stay ordered instead of overflowing.
	const limit = 9e15
	return time.UnixMicro(int64(max(min(marker.expires, limit), -limit) * 1000)), true
}

// ceilMillis returns t in Unix milliseconds, rounded up.
func ceilMillis(t time.Time) int64 {
	ms := t.UnixMilli()
	if time.UnixMilli(ms).Before(t) {
		ms++
	}
	return ms
}
