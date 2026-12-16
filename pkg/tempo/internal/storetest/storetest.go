// Package storetest holds tests every tempo.AtomicStore implementation runs.
package storetest

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// RunAtomicStore runs the tempo.AtomicStore Update tests against stores open
// returns; each call must return an empty store no other test uses.
func RunAtomicStore(t *testing.T, open func(t *testing.T) tempo.AtomicStore) {
	t.Helper()
	ctx := context.Background()

	t.Run("set, noop and delete", func(t *testing.T) {
		store := open(t)
		var seen []string
		record := func(current string, ok bool) {
			if ok {
				seen = append(seen, current)
			} else {
				seen = append(seen, "<missing>")
			}
		}

		require.NoError(t, store.Update(ctx, "k", func(current string, ok bool) (tempo.Change, error) {
			record(current, ok)
			return tempo.Change{Op: tempo.ChangeSet, Value: "first"}, nil
		}))
		require.NoError(t, store.Update(ctx, "k", func(current string, ok bool) (tempo.Change, error) {
			record(current, ok)
			return tempo.Change{}, nil
		}))
		value, ok, err := store.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "first", value, "a noop leaves the value")

		require.NoError(t, store.Update(ctx, "k", func(current string, ok bool) (tempo.Change, error) {
			record(current, ok)
			return tempo.Change{Op: tempo.ChangeDelete}, nil
		}))
		_, ok, err = store.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok, "a delete removes the key")

		require.NoError(t, store.Update(ctx, "k", func(current string, ok bool) (tempo.Change, error) {
			record(current, ok)
			return tempo.Change{Op: tempo.ChangeDelete}, nil
		}))
		assert.Equal(t, []string{"<missing>", "first", "first", "<missing>"}, seen)
	})

	t.Run("an empty value is present", func(t *testing.T) {
		store := open(t)
		require.NoError(t, store.Put(ctx, "k", ""))
		var present bool
		require.NoError(t, store.Update(ctx, "k", func(current string, ok bool) (tempo.Change, error) {
			present = ok
			return tempo.Change{Op: tempo.ChangeSet, Value: "next"}, nil
		}))
		assert.True(t, present)
		value, _, err := store.Get(ctx, "k")
		require.NoError(t, err)
		assert.Equal(t, "next", value)
	})

	t.Run("a callback error writes nothing", func(t *testing.T) {
		store := open(t)
		require.NoError(t, store.Put(ctx, "k", "kept"))
		refused := errors.New("refused")
		err := store.Update(ctx, "k", func(string, bool) (tempo.Change, error) {
			return tempo.Change{Op: tempo.ChangeDelete}, refused
		})
		require.ErrorIs(t, err, refused)
		value, ok, err := store.Get(ctx, "k")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "kept", value)
	})

	t.Run("an unknown op is an error", func(t *testing.T) {
		store := open(t)
		err := store.Update(ctx, "k", func(string, bool) (tempo.Change, error) {
			return tempo.Change{Op: tempo.ChangeOp(99), Value: "x"}, nil
		})
		require.Error(t, err)
		_, ok, err := store.Get(ctx, "k")
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("concurrent updates lose no write", func(t *testing.T) {
		store := open(t)
		const workers, increments = 8, 10
		var wg sync.WaitGroup
		errs := make(chan error, workers*increments)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range increments {
					errs <- store.Update(ctx, "counter", func(current string, ok bool) (tempo.Change, error) {
						n := 0
						if ok {
							var err error
							if n, err = strconv.Atoi(current); err != nil {
								return tempo.Change{}, err
							}
						}
						return tempo.Change{Op: tempo.ChangeSet, Value: strconv.Itoa(n + 1)}, nil
					})
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		value, ok, err := store.Get(ctx, "counter")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, strconv.Itoa(workers*increments), value)
	})

	t.Run("concurrent first writes have one winner", func(t *testing.T) {
		store := open(t)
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
				err := store.Update(ctx, "claim", func(_ string, ok bool) (tempo.Change, error) {
					won = !ok
					if ok {
						return tempo.Change{}, nil
					}
					return tempo.Change{Op: tempo.ChangeSet, Value: strconv.Itoa(i)}, nil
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
