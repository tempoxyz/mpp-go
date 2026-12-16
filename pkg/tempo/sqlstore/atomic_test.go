package sqlstore

import (
	"context"
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/storetest"
	"github.com/tempoxyz/mpp-go/pkg/store"
)

var _ storetest.Store = (*Store)(nil)

func TestStoreContract(t *testing.T) {
	t.Parallel()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			storetest.Run(t, func(t *testing.T) (storetest.Store, storetest.Elapse) {
				db, table := b.open(t)
				st, err := New(db, b.dialect, Options{Table: table})
				require.NoError(t, err)
				return st, storetest.Sleep
			})
		})
	}
}

func TestStoreUpdateExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *Store, _ *sql.DB, _ string) {
		insertExpired(t, st, "k", "lapsed")
		var present bool
		require.NoError(t, st.Update(ctx, "k", func(_ string, ok bool) (store.Change, error) {
			present = ok
			return store.Change{Op: store.ChangeSet, Value: "fresh"}, nil
		}))
		assert.False(t, present, "an expired entry is missing to the callback")
		value, ok, err := st.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "fresh", value, "ChangeSet replaces an expired entry")

		// ChangeSet replaces a live claim's expiry, as Put does.
		ok, err = st.PutIfAbsentUntil(ctx, "live", "claim", time.Now().Add(time.Hour))
		require.NoError(t, err)
		require.True(t, ok)
		require.NoError(t, st.Update(ctx, "live", func(current string, ok bool) (store.Change, error) {
			assert.True(t, ok)
			assert.Equal(t, "claim", current)
			return store.Change{Op: store.ChangeSet, Value: "kept"}, nil
		}))
		var expires sql.NullFloat64
		require.NoError(t, st.db.QueryRowContext(ctx,
			st.prepare("SELECT expires FROM "+st.table+" WHERE key = ?"), "live").Scan(&expires))
		assert.False(t, expires.Valid)

		// A delete of an expired entry deletes nothing live.
		insertExpired(t, st, "gone", "lapsed")
		require.NoError(t, st.Update(ctx, "gone", func(_ string, ok bool) (store.Change, error) {
			assert.False(t, ok)
			return store.Change{Op: store.ChangeDelete}, nil
		}))
		_, ok, err = st.Get(ctx, "gone")
		require.NoError(t, err)
		assert.False(t, ok)
	})
}

func TestStoreUpdateConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *Store, _ *sql.DB, _ string) {
		require.NoError(t, st.Put(ctx, "k", "0"))
		calls := 0
		err := st.Update(ctx, "k", func(string, bool) (store.Change, error) {
			calls++
			// Another writer changes the key before every commit.
			require.NoError(t, st.Put(ctx, "k", strconv.Itoa(calls)))
			return store.Change{Op: store.ChangeDelete}, nil
		})
		require.ErrorIs(t, err, store.ErrUpdateConflict)
		assert.Equal(t, store.DefaultUpdateMaxAttempts, calls)
		value, ok, err := st.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, strconv.Itoa(calls), value)
	})
}

func TestStoreUpdateMatchesTheExpiryItRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *Store, _ *sql.DB, _ string) {
		ok, err := st.PutIfAbsentUntil(ctx, "k", "claim", time.Now().Add(time.Hour))
		require.NoError(t, err)
		require.True(t, ok)
		calls := 0
		require.NoError(t, st.Update(ctx, "k", func(current string, ok bool) (store.Change, error) {
			calls++
			if calls == 1 {
				// Another writer replaces the entry with the same value and a
				// new expiry, as a claim made after the entry expired would.
				_, err := st.db.ExecContext(ctx, st.prepare("UPDATE "+st.table+" SET expires = ? WHERE key = ?"),
					millis(time.Now().Add(2*time.Hour)), "k")
				require.NoError(t, err)
			}
			return store.Change{Op: store.ChangeSet, Value: "next"}, nil
		}))
		assert.Equal(t, 2, calls, "a row whose expiry changed since the read is a conflict")
		value, _, err := st.Get(ctx, "k")
		require.NoError(t, err)
		assert.Equal(t, "next", value)
	})
}

func TestStorePutUntilWritesExpires(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *Store, _ *sql.DB, _ string) {
		expiresAt := time.Now().Add(time.Hour)
		require.NoError(t, store.Put(ctx, st, "k", "v", store.PutOptions{TTL: time.Hour}))
		var expires sql.NullFloat64
		require.NoError(t, st.db.QueryRowContext(ctx,
			st.prepare("SELECT expires FROM "+st.table+" WHERE key = ?"), "k").Scan(&expires))
		require.True(t, expires.Valid)
		assert.InDelta(t, millis(expiresAt), expires.Float64, float64(time.Minute.Milliseconds()))
	})
}
