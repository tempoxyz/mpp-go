// Package storetest is the contract every store.Store implementation this
// SDK ships runs: the base Store, values that expire (Put with
// store.PutOptions.TTL), store.AtomicStore's Update and the replay claim
// helpers store.TryClaim and store.ReleaseClaim.
package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/store"
)

// Store is every interface of package store, which each store this SDK
// ships implements.
type Store interface {
	store.AtomicStore
	store.Claimer
	store.ClaimReleaser
}

// update runs s.Update, dropping its result.
func update(ctx context.Context, s store.AtomicStore, key string, fn store.UpdateFunc) error {
	_, err := s.Update(ctx, key, fn)
	return err
}

// Elapse lets d pass for a store's expiries: it sleeps, and fast-forwards a
// test server's clock where the store has one.
type Elapse func(d time.Duration)

// Open returns an empty store no other test uses, and how to let time pass
// for it.
type Open[S store.Store] func(t *testing.T) (S, Elapse)

// Sleep is the Elapse of a store that measures expiry with this process's
// clock.
func Sleep(d time.Duration) { time.Sleep(d) }

// ttl is how long values the tests expire live, long enough for a loaded
// database to answer the reads that expect them live; elapsed lets them
// expire.
const (
	ttl     = 250 * time.Millisecond
	elapsed = 300 * time.Millisecond
)

// Run runs the whole contract: RunStore, RunExpiring, RunAtomicStore and
// RunClaims.
func Run(t *testing.T, open Open[Store]) {
	t.Helper()
	t.Run("store", func(t *testing.T) { RunStore(t, open) })
	t.Run("expiring", func(t *testing.T) { RunExpiring(t, open) })
	t.Run("atomic", func(t *testing.T) {
		RunAtomicStore(t, func(t *testing.T) store.AtomicStore { s, _ := open(t); return s })
	})
	t.Run("claims", func(t *testing.T) {
		RunClaims(t, func(t *testing.T) (store.AtomicStore, Elapse) { return open(t) })
	})
}

// RunStore tests the base store.Store methods.
func RunStore(t *testing.T, open Open[Store]) {
	t.Helper()
	ctx := context.Background()

	t.Run("get, put and delete", func(t *testing.T) {
		s, _ := open(t)
		_, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok, "a missing key")

		require.NoError(t, s.Put(ctx, "k", "first"))
		require.NoError(t, s.Put(ctx, "k", "second"))
		value, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "second", value, "a put replaces the value")

		require.NoError(t, s.Delete(ctx, "k"))
		_, ok, err = s.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok, "a delete removes the key")
		require.NoError(t, s.Delete(ctx, "k"), "deleting a missing key is not an error")
	})
}

// RunExpiring tests values that expire: Put with store.PutOptions.TTL.
func RunExpiring(t *testing.T, open Open[Store]) {
	t.Helper()
	ctx := context.Background()

	t.Run("a value expires", func(t *testing.T) {
		s, elapse := open(t)
		require.NoError(t, s.Put(ctx, "live", "v", store.PutOptions{TTL: time.Hour}))
		value, ok, err := s.Get(ctx, "live")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "v", value, "a value reads back until it expires")

		require.NoError(t, s.Put(ctx, "k", "v", store.PutOptions{TTL: ttl}))
		elapse(elapsed)
		_, ok, err = s.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok, "reads return missing once the value expires")
		var present bool
		require.NoError(t, update(ctx, s, "k", func(_ string, ok bool) (store.Change, error) {
			present = ok
			return store.Change{}, nil
		}))
		assert.False(t, present, "an expired value is missing to Update")
		claimed, err := store.TryClaim(ctx, s, "k", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.True(t, claimed, "an expired value's key is unclaimed")
	})

	t.Run("a JSON value expires and reads back as written", func(t *testing.T) {
		// Stores that keep the expiry with the value embed a JSON value in
		// mppx's "mppx:expiring" record; reads must return it unchanged.
		s, elapse := open(t)
		for _, value := range []string{`{"amount":"1","payer":"0xabc"}`, `"v"`, "12", "null", `[1, {"a": true}]`} {
			require.NoError(t, s.Put(ctx, "live", value, store.PutOptions{TTL: time.Hour}))
			got, ok, err := s.Get(ctx, "live")
			require.NoError(t, err)
			assert.True(t, ok, value)
			assert.Equal(t, value, got)
			require.NoError(t, update(ctx, s, "live", func(current string, ok bool) (store.Change, error) {
				assert.True(t, ok, value)
				assert.Equal(t, value, current, "Update sees the value as Get does")
				return store.Change{}, nil
			}))
		}
		require.NoError(t, s.Put(ctx, "k", `{"amount":"1"}`, store.PutOptions{TTL: ttl}))
		elapse(elapsed)
		_, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok, "reads return missing once the value expires")
	})

	t.Run("a value shaped like an expiring record reads back as written", func(t *testing.T) {
		// mppx escapes a value of its "mppx:expiring" record's shape, so it
		// never passes for an expiry.
		s, elapse := open(t)
		const shaped = `{"expires":1,"type":"mppx:expiring","value":"inner"}`
		require.NoError(t, s.Put(ctx, "put", shaped))
		require.NoError(t, s.Put(ctx, "ttl", shaped, store.PutOptions{TTL: time.Hour}))
		require.NoError(t, update(ctx, s, "update", func(string, bool) (store.Change, error) {
			return store.Change{Op: store.ChangeSet, Value: shaped}, nil
		}))
		elapse(elapsed)
		for _, key := range []string{"put", "ttl", "update"} {
			value, ok, err := s.Get(ctx, key)
			require.NoError(t, err)
			assert.True(t, ok, key)
			assert.Equal(t, shaped, value, key)
		}
	})

	t.Run("a later put replaces the expiry", func(t *testing.T) {
		s, elapse := open(t)
		require.NoError(t, s.Put(ctx, "k", "v", store.PutOptions{TTL: ttl}))
		require.NoError(t, s.Put(ctx, "k", "kept"))
		require.NoError(t, s.Put(ctx, "other", "v", store.PutOptions{TTL: ttl}))
		require.NoError(t, s.Put(ctx, "other", "kept", store.PutOptions{}))
		elapse(elapsed)
		for _, key := range []string{"k", "other"} {
			value, ok, err := s.Get(ctx, key)
			require.NoError(t, err)
			assert.True(t, ok, key)
			assert.Equal(t, "kept", value, key)
		}
	})

	t.Run("a later update replaces the expiry", func(t *testing.T) {
		s, elapse := open(t)
		require.NoError(t, s.Put(ctx, "k", "v", store.PutOptions{TTL: ttl}))
		require.NoError(t, update(ctx, s, "k", func(string, bool) (store.Change, error) {
			return store.Change{Op: store.ChangeSet, Value: "kept"}, nil
		}))
		elapse(elapsed)
		value, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "kept", value)
	})

	t.Run("a put with a ttl replaces a value that never expires", func(t *testing.T) {
		s, elapse := open(t)
		require.NoError(t, s.Put(ctx, "k", "v"))
		require.NoError(t, s.Put(ctx, "k", "short", store.PutOptions{TTL: ttl}))
		elapse(elapsed)
		_, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("a negative ttl or extra options store nothing", func(t *testing.T) {
		s, _ := open(t)
		require.Error(t, s.Put(ctx, "k", "v", store.PutOptions{TTL: -time.Second}))
		require.Error(t, s.Put(ctx, "k", "v", store.PutOptions{TTL: time.Hour}, store.PutOptions{TTL: time.Hour}),
			"more than one PutOptions is an error")
		_, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok)
	})
}

// RunAtomicStore runs the store.AtomicStore Update tests against stores open
// returns; each call must return an empty store no other test uses.
func RunAtomicStore(t *testing.T, open func(t *testing.T) store.AtomicStore) {
	t.Helper()
	ctx := context.Background()

	t.Run("set, noop and delete", func(t *testing.T) {
		s := open(t)
		var seen []string
		record := func(current string, ok bool) {
			if ok {
				seen = append(seen, current)
			} else {
				seen = append(seen, "<missing>")
			}
		}

		require.NoError(t, update(ctx, s, "k", func(current string, ok bool) (store.Change, error) {
			record(current, ok)
			return store.Change{Op: store.ChangeSet, Value: "first"}, nil
		}))
		require.NoError(t, update(ctx, s, "k", func(current string, ok bool) (store.Change, error) {
			record(current, ok)
			return store.Change{}, nil
		}))
		value, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "first", value, "a noop leaves the value")

		require.NoError(t, update(ctx, s, "k", func(current string, ok bool) (store.Change, error) {
			record(current, ok)
			return store.Change{Op: store.ChangeDelete}, nil
		}))
		_, ok, err = s.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok, "a delete removes the key")

		require.NoError(t, update(ctx, s, "k", func(current string, ok bool) (store.Change, error) {
			record(current, ok)
			return store.Change{Op: store.ChangeDelete}, nil
		}))
		assert.Equal(t, []string{"<missing>", "first", "first", "<missing>"}, seen)
	})

	t.Run("update returns the committed change's result", func(t *testing.T) {
		s := open(t)
		result, err := s.Update(ctx, "k", func(string, bool) (store.Change, error) {
			return store.Change{Op: store.ChangeSet, Value: "v", Result: "set"}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, "set", result)
		result, err = s.Update(ctx, "k", func(string, bool) (store.Change, error) {
			return store.Change{Result: 7}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, 7, result, "a noop returns its result")
		deleted, err := store.Update[bool](ctx, s, "k", func(_ string, ok bool) (store.Change, error) {
			return store.Change{Op: store.ChangeDelete, Result: ok}, nil
		})
		require.NoError(t, err)
		assert.True(t, deleted, "store.Update returns a typed result")
		missing, err := store.Update[string](ctx, s, "k", func(string, bool) (store.Change, error) {
			return store.Change{}, nil
		})
		require.NoError(t, err)
		assert.Empty(t, missing, "a nil result is the zero value")
		_, err = store.Update[string](ctx, s, "k", func(string, bool) (store.Change, error) {
			return store.Change{Result: 1}, nil
		})
		require.Error(t, err, "a result of another type is an error")
	})

	t.Run("an empty value is present", func(t *testing.T) {
		s := open(t)
		require.NoError(t, s.Put(ctx, "k", ""))
		var present bool
		require.NoError(t, update(ctx, s, "k", func(current string, ok bool) (store.Change, error) {
			present = ok
			return store.Change{Op: store.ChangeSet, Value: "next"}, nil
		}))
		assert.True(t, present)
		value, _, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.Equal(t, "next", value)
	})

	t.Run("a callback error writes nothing", func(t *testing.T) {
		s := open(t)
		require.NoError(t, s.Put(ctx, "k", "kept"))
		refused := errors.New("refused")
		err := update(ctx, s, "k", func(string, bool) (store.Change, error) {
			return store.Change{Op: store.ChangeDelete}, refused
		})
		require.ErrorIs(t, err, refused)
		value, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "kept", value)
	})

	t.Run("an unknown op is an error", func(t *testing.T) {
		s := open(t)
		err := update(ctx, s, "k", func(string, bool) (store.Change, error) {
			return store.Change{Op: store.ChangeOp(99), Value: "x"}, nil
		})
		require.Error(t, err)
		_, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("concurrent updates lose no write", func(t *testing.T) {
		s := open(t)
		const workers, increments = 8, 10
		var wg sync.WaitGroup
		errs := make(chan error, workers*increments)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range increments {
					errs <- update(ctx, s, "counter", func(current string, ok bool) (store.Change, error) {
						n := 0
						if ok {
							var err error
							if n, err = strconv.Atoi(current); err != nil {
								return store.Change{}, err
							}
						}
						return store.Change{Op: store.ChangeSet, Value: strconv.Itoa(n + 1)}, nil
					})
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		value, ok, err := s.Get(ctx, "counter")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, strconv.Itoa(workers*increments), value)
	})

	t.Run("concurrent first writes have one winner", func(t *testing.T) {
		s := open(t)
		const workers = 8
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			wins int
		)
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var won bool
				err := update(ctx, s, "claim", func(_ string, ok bool) (store.Change, error) {
					won = !ok
					if ok {
						return store.Change{}, nil
					}
					return store.Change{Op: store.ChangeSet, Value: strconv.Itoa(i)}, nil
				})
				assert.NoError(t, err)
				if won {
					mu.Lock()
					wins++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		assert.Equal(t, 1, wins)
	})
}

// RunClaims tests store.TryClaim and store.ReleaseClaim.
func RunClaims(t *testing.T, open Open[store.AtomicStore]) {
	t.Helper()
	ctx := context.Background()

	t.Run("first claim wins until it expires", func(t *testing.T) {
		s, elapse := open(t)
		claimed, err := store.TryClaim(ctx, s, "k", time.Now().Add(-time.Second))
		require.NoError(t, err)
		assert.False(t, claimed, "an expiry that has passed never claims")
		_, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok, "and stores nothing")

		expires := time.Now().Add(time.Hour).Truncate(time.Millisecond)
		claimed, err = store.TryClaim(ctx, s, "k", expires)
		require.NoError(t, err)
		assert.True(t, claimed)
		claimed, err = store.TryClaim(ctx, s, "k", time.Now().Add(2*time.Hour))
		require.NoError(t, err)
		assert.False(t, claimed, "an unexpired claim blocks another")

		value, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		require.True(t, ok)
		assert.JSONEq(t, `{"expires":`+strconv.FormatInt(expires.UnixMilli(), 10)+`,"type":"mppx:replay"}`, value,
			"an unowned claim is mppx's ReplayMarker without an owner")

		claimed, err = store.TryClaim(ctx, s, "short", time.Now().Add(ttl))
		require.NoError(t, err)
		require.True(t, claimed)
		elapse(elapsed)
		claimed, err = store.TryClaim(ctx, s, "short", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.True(t, claimed, "an expired claim can be claimed again")
	})

	t.Run("another value blocks a claim", func(t *testing.T) {
		s, _ := open(t)
		require.NoError(t, s.Put(ctx, "k", "value"))
		claimed, err := store.TryClaim(ctx, s, "k", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.False(t, claimed)
		value, _, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.Equal(t, "value", value)
	})

	t.Run("a lapsed marker stored without an expiry is unclaimed", func(t *testing.T) {
		// mppx's update fallback, and an Update-only store, leave a claim in
		// place after it lapses, with no backend expiry.
		s, _ := open(t)
		require.NoError(t, update(ctx, s, "k", func(string, bool) (store.Change, error) {
			return store.Change{Op: store.ChangeSet, Value: `{"expires":1,"owner":"a","type":"mppx:replay"}`}, nil
		}))
		claimed, err := store.TryClaim(ctx, s, "k", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.True(t, claimed)

		require.NoError(t, s.Put(ctx, "put", `{"expires":1,"type":"mppx:replay"}`))
		claimed, err = store.TryClaim(ctx, s, "put", time.Now().Add(time.Hour), "b")
		require.NoError(t, err)
		assert.True(t, claimed)
	})

	t.Run("a live mppx marker blocks a claim and its owner releases it", func(t *testing.T) {
		s, _ := open(t)
		require.NoError(t, s.Put(ctx, "k", `{"expires":9e15,"owner":"a","type":"mppx:replay"}`))
		claimed, err := store.TryClaim(ctx, s, "k", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.False(t, claimed)
		require.NoError(t, store.ReleaseClaim(ctx, s, "k", "a"))
		_, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("concurrent first claims have one winner", func(t *testing.T) {
		s, _ := open(t)
		const workers = 16
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			wins int
		)
		expires := time.Now().Add(time.Hour)
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				claimed, err := store.TryClaim(ctx, s, "claim", expires, "owner-"+strconv.Itoa(i))
				assert.NoError(t, err)
				if claimed {
					mu.Lock()
					wins++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		assert.Equal(t, 1, wins)
	})

	t.Run("only the owner releases a claim", func(t *testing.T) {
		s, _ := open(t)
		expires := time.Now().Add(time.Hour).Truncate(time.Millisecond)
		claimed, err := store.TryClaim(ctx, s, "k", expires, "a")
		require.NoError(t, err)
		require.True(t, claimed)
		value, _, err := s.Get(ctx, "k")
		require.NoError(t, err)
		var marker store.ReplayMarker
		require.NoError(t, json.Unmarshal([]byte(value), &marker))
		owner := "a"
		assert.Equal(t, store.ReplayMarker{Expires: expires.UnixMilli(), Owner: &owner, Type: store.ReplayMarkerType}, marker)

		require.NoError(t, store.ReleaseClaim(ctx, s, "k", "b"))
		claimed, err = store.TryClaim(ctx, s, "k", expires, "b")
		require.NoError(t, err)
		assert.False(t, claimed, "another owner's release leaves the claim")

		require.NoError(t, store.ReleaseClaim(ctx, s, "k", "a"))
		claimed, err = store.TryClaim(ctx, s, "k", expires, "b")
		require.NoError(t, err)
		assert.True(t, claimed, "the owner's release frees the key")
	})

	t.Run("an empty owner is an owner", func(t *testing.T) {
		s, _ := open(t)
		expires := time.Now().Add(time.Hour).Truncate(time.Millisecond)
		claimed, err := store.TryClaim(ctx, s, "owned", expires, "")
		require.NoError(t, err)
		require.True(t, claimed)
		value, _, err := s.Get(ctx, "owned")
		require.NoError(t, err)
		assert.JSONEq(t, `{"expires":`+strconv.FormatInt(expires.UnixMilli(), 10)+`,"owner":"","type":"mppx:replay"}`, value)

		claimed, err = store.TryClaim(ctx, s, "unowned", expires)
		require.NoError(t, err)
		require.True(t, claimed)
		require.NoError(t, store.ReleaseClaim(ctx, s, "unowned", ""))
		_, ok, err := s.Get(ctx, "unowned")
		require.NoError(t, err)
		assert.True(t, ok, "an empty owner does not release an unowned claim")

		require.NoError(t, store.ReleaseClaim(ctx, s, "owned", ""))
		_, ok, err = s.Get(ctx, "owned")
		require.NoError(t, err)
		assert.False(t, ok, "the empty owner releases its claim")
	})

	t.Run("release leaves unowned claims and other values", func(t *testing.T) {
		s, _ := open(t)
		claimed, err := store.TryClaim(ctx, s, "unowned", time.Now().Add(time.Hour))
		require.NoError(t, err)
		require.True(t, claimed)
		require.NoError(t, store.ReleaseClaim(ctx, s, "unowned", "a"))
		_, ok, err := s.Get(ctx, "unowned")
		require.NoError(t, err)
		assert.True(t, ok)

		require.NoError(t, s.Put(ctx, "value", `{"owner":"a"}`))
		require.NoError(t, store.ReleaseClaim(ctx, s, "value", "a"))
		_, ok, err = s.Get(ctx, "value")
		require.NoError(t, err)
		assert.True(t, ok)

		require.NoError(t, store.ReleaseClaim(ctx, s, "missing", "a"))
	})

	t.Run("more than one owner is an error", func(t *testing.T) {
		s, _ := open(t)
		_, err := store.TryClaim(ctx, s, "k", time.Now().Add(time.Hour), "a", "b")
		require.Error(t, err)
		_, ok, err := s.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok)
	})
}

// Seed writes value at key as a release before store.TryClaim wrote replay
// keys: as is, without mppx's records or escaping, with the store's own
// expiry at expiresAt (PutIfAbsentUntil), or never expiring when expiresAt is
// zero (PutIfAbsent).
type Seed func(t *testing.T, key, value string, expiresAt time.Time)

// RunLegacyClaims tests that replay keys written by releases before
// store.TryClaim, with PutIfAbsent (the replayed hash or challenge ID, kept
// forever) or PutIfAbsentUntil (kept until a deadline), still count as
// claimed: TryClaim refuses them until their expiry, or forever when they
// have none, and ReleaseClaim leaves them.
func RunLegacyClaims(t *testing.T, open func(t *testing.T) (store.AtomicStore, Seed, Elapse)) {
	t.Helper()
	ctx := context.Background()
	const (
		hash      = "0x5f3c9a1b2d4e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8"
		challenge = "kM9xPqWvT2nJrHcY5zLsA8bD0fGiE7uX"
	)

	t.Run("a key put if absent blocks claims forever", func(t *testing.T) {
		s, seed, elapse := open(t)
		seed(t, "hash", hash, time.Time{})
		seed(t, "proof", challenge, time.Time{})
		seed(t, "json", `{"challengeId":"x"}`, time.Time{})
		elapse(elapsed)
		for _, key := range []string{"hash", "proof", "json"} {
			claimed, err := store.TryClaim(ctx, s, key, time.Now().Add(time.Hour))
			require.NoError(t, err)
			assert.False(t, claimed, key)
			claimed, err = store.TryClaim(ctx, s, key, time.UnixMilli(9e15), "owner")
			require.NoError(t, err)
			assert.False(t, claimed, "%s: an owned claim is refused too", key)
			require.NoError(t, store.ReleaseClaim(ctx, s, key, "owner"))
			_, ok, err := s.Get(ctx, key)
			require.NoError(t, err)
			assert.True(t, ok, "%s: a release leaves a legacy key", key)
		}
		value, _, err := s.Get(ctx, "hash")
		require.NoError(t, err)
		assert.Equal(t, hash, value, "a legacy key reads as written")
	})

	t.Run("a key put if absent until a deadline blocks claims until it", func(t *testing.T) {
		s, seed, elapse := open(t)
		seed(t, "live", hash, time.Now().Add(time.Hour))
		seed(t, "short", challenge, time.Now().Add(ttl))
		for _, key := range []string{"live", "short"} {
			claimed, err := store.TryClaim(ctx, s, key, time.Now().Add(time.Hour))
			require.NoError(t, err)
			assert.False(t, claimed, key)
		}
		elapse(elapsed)
		claimed, err := store.TryClaim(ctx, s, "live", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.False(t, claimed, "a legacy key blocks claims until its deadline")
		claimed, err = store.TryClaim(ctx, s, "short", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.True(t, claimed, "an expired legacy key can be claimed")
	})
}
