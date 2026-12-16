package tempo_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/storetest"
)

func TestMemoryStoreUpdate(t *testing.T) {
	t.Parallel()
	storetest.RunAtomicStore(t, func(*testing.T) tempo.AtomicStore { return tempo.NewMemoryStore() })
}

func TestMemoryStoreUpdateExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := tempo.NewMemoryStore()

	ok, err := store.PutIfAbsentUntil(ctx, "k", "claim", time.Now().Add(30*time.Millisecond))
	require.NoError(t, err)
	require.True(t, ok)
	time.Sleep(40 * time.Millisecond)
	var present bool
	require.NoError(t, store.Update(ctx, "k", func(_ string, ok bool) (tempo.Change, error) {
		present = ok
		return tempo.Change{}, nil
	}))
	assert.False(t, present, "an expired entry is missing to the callback")

	// ChangeSet replaces a live claim's expiry, as Put does.
	ok, err = store.PutIfAbsentUntil(ctx, "k", "claim", time.Now().Add(30*time.Millisecond))
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, store.Update(ctx, "k", func(current string, ok bool) (tempo.Change, error) {
		assert.True(t, ok)
		assert.Equal(t, "claim", current)
		return tempo.Change{Op: tempo.ChangeSet, Value: "kept"}, nil
	}))
	time.Sleep(40 * time.Millisecond)
	value, ok, err := store.Get(ctx, "k")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "kept", value)
}
