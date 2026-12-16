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
// ({"expires":<Unix ms>,"owner":"…","type":"mppx:replay"}, owner only when
// set), so mppx and mpp-go servers sharing a backend read each other's
// claims.
type ReplayMarker struct {
	// Expires is when the claim lapses, in Unix milliseconds.
	Expires int64 `json:"expires"`
	// Owner identifies the attempt ReleaseClaim lets release the claim;
	// empty for an unowned claim.
	Owner string `json:"owner,omitempty"`
	// Type is always ReplayMarkerType.
	Type string `json:"type"`
}

// ErrClaimOwnerRequired reports a ReleaseClaim without an owner.
var ErrClaimOwnerRequired = errors.New("store: ReleaseClaim needs an owner")

// TryClaim atomically records the first use of a replay key through expires,
// mppx's tryClaim(store, key, expires, owner).
//
// It returns true when this call recorded the key, and false when the key
// already holds an unexpired claim or any other value, or when expires is not
// in the future. A non-empty owner lets ReleaseClaim with the same owner
// release the claim; an empty owner makes an unowned claim.
//
// When s implements ExpiringStore (every store this SDK ships does), the
// claim is one PutIfAbsentUntil of the ReplayMarker, so the backend drops it
// at its expiry; this is mppx's optional tryClaim fast path, and owned claims
// still release through Update. Otherwise it falls back to Update, as mppx
// does: an expired marker counts as unclaimed. redisstore rounds the expiry
// up to whole seconds, so a key may stay claimed up to a second past expires,
// never less.
func TryClaim(ctx context.Context, s AtomicStore, key string, expires time.Time, owner string) (bool, error) {
	if !expires.After(time.Now()) {
		return false, nil
	}
	value, err := json.Marshal(ReplayMarker{Expires: expires.UnixMilli(), Owner: owner, Type: ReplayMarkerType})
	if err != nil {
		return false, err
	}
	if expiring, ok := s.(ExpiringStore); ok {
		claimed, err := expiring.PutIfAbsentUntil(ctx, key, string(value), expires)
		if err != nil {
			return false, err
		}
		return claimed && expires.After(time.Now()), nil
	}
	var claimed bool
	err = s.Update(ctx, key, func(current string, ok bool) (Change, error) {
		claimed = false
		now := time.Now()
		if !expires.After(now) {
			return Change{}, nil
		}
		if ok {
			marker, isMarker := parseReplayMarker(current)
			if !isMarker || marker.expires > float64(now.UnixMilli()) {
				return Change{}, nil
			}
		}
		claimed = true
		return Change{Op: ChangeSet, Value: string(value)}, nil
	})
	if err != nil {
		return false, err
	}
	return claimed && expires.After(time.Now()), nil
}

// ReleaseClaim releases key's replay claim only while it belongs to owner,
// mppx's releaseClaim(store, key, owner): it deletes a ReplayMarker whose
// owner matches, in one Update, and leaves any other value, an unowned claim
// or another owner's claim in place. It fails with ErrClaimOwnerRequired for
// an empty owner.
func ReleaseClaim(ctx context.Context, s AtomicStore, key, owner string) error {
	if owner == "" {
		return ErrClaimOwnerRequired
	}
	return s.Update(ctx, key, func(current string, ok bool) (Change, error) {
		if !ok {
			return Change{}, nil
		}
		if marker, isMarker := parseReplayMarker(current); isMarker && marker.owner != nil && *marker.owner == owner {
			return Change{Op: ChangeDelete}, nil
		}
		return Change{}, nil
	})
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
