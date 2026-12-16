package sqlstore

import (
	"context"
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/storetest"
)

var _ tempo.AtomicStore = (*Store)(nil)

func TestStoreUpdate(t *testing.T) {
	t.Parallel()
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			storetest.RunAtomicStore(t, func(t *testing.T) tempo.AtomicStore {
				db, table := b.open(t)
				store, err := New(db, b.dialect, Options{Table: table})
				require.NoError(t, err)
				return store
			})
		})
	}
}

func TestStoreUpdateExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, store *Store, _ *sql.DB, _ string) {
		insertExpired(t, store, "k", "lapsed")
		var present bool
		require.NoError(t, store.Update(ctx, "k", func(_ string, ok bool) (tempo.Change, error) {
			present = ok
			return tempo.Change{Op: tempo.ChangeSet, Value: "fresh"}, nil
		}))
		assert.False(t, present, "an expired entry is missing to the callback")
		value, ok, err := store.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "fresh", value, "ChangeSet replaces an expired entry")

		// ChangeSet replaces a live claim's expiry, as Put does.
		ok, err = store.PutIfAbsentUntil(ctx, "live", "claim", time.Now().Add(time.Hour))
		require.NoError(t, err)
		require.True(t, ok)
		require.NoError(t, store.Update(ctx, "live", func(current string, ok bool) (tempo.Change, error) {
			assert.True(t, ok)
			assert.Equal(t, "claim", current)
			return tempo.Change{Op: tempo.ChangeSet, Value: "kept"}, nil
		}))
		var expires sql.NullFloat64
		require.NoError(t, store.db.QueryRowContext(ctx,
			store.prepare("SELECT expires FROM "+store.table+" WHERE key = ?"), "live").Scan(&expires))
		assert.False(t, expires.Valid)

		// A delete of an expired entry deletes nothing live.
		insertExpired(t, store, "gone", "lapsed")
		require.NoError(t, store.Update(ctx, "gone", func(_ string, ok bool) (tempo.Change, error) {
			assert.False(t, ok)
			return tempo.Change{Op: tempo.ChangeDelete}, nil
		}))
		_, ok, err = store.Get(ctx, "gone")
		require.NoError(t, err)
		assert.False(t, ok)
	})
}

func TestStoreUpdateConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, store *Store, _ *sql.DB, _ string) {
		require.NoError(t, store.Put(ctx, "k", "0"))
		calls := 0
		err := store.Update(ctx, "k", func(string, bool) (tempo.Change, error) {
			calls++
			// Another writer changes the key before every commit.
			require.NoError(t, store.Put(ctx, "k", strconv.Itoa(calls)))
			return tempo.Change{Op: tempo.ChangeDelete}, nil
		})
		require.ErrorIs(t, err, tempo.ErrUpdateConflict)
		assert.Equal(t, tempo.DefaultUpdateMaxAttempts, calls)
		value, ok, err := store.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, strconv.Itoa(calls), value)
	})
}
