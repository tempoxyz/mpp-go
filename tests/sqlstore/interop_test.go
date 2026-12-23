package sqlstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo/sqlstore"
)

// mppxRecord is the value mppx's Store.sql writes for
// put(key, value, { ttlMs }): Json.stringify({ expires, type: 'mppx:expiring', value }).
func mppxRecord(expires int64, value string) string {
	return fmt.Sprintf(`{"expires":%d,"type":"mppx:expiring","value":%s}`, expires, value)
}

// rawRow reads key's stored value and expires column.
func rawRow(t *testing.T, st *sqlstore.Store, db *sql.DB, table string, key string) (string, sql.NullFloat64) {
	t.Helper()
	var (
		value   string
		expires sql.NullFloat64
	)
	require.NoError(t, db.QueryRowContext(context.Background(),
		"SELECT value, expires FROM "+table+" WHERE key = $1", key).Scan(&value, &expires))
	return value, expires
}

// insertRow writes key as mppx's Store.sql does: value and its expires column.
func insertRow(t *testing.T, st *sqlstore.Store, db *sql.DB, table string, key, value string, expires any) {
	t.Helper()
	createTable(t, st)
	_, err := db.ExecContext(context.Background(),
		"INSERT INTO "+table+" (key, value, expires) VALUES ($1, $2, $3)", key, value, expires)
	require.NoError(t, err)
}

func TestStoreWritesMppxExpiringRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *sqlstore.Store, db *sql.DB, table string) {
		before := time.Now()
		require.NoError(t, st.Put(ctx, "k", `{"amount":"1"}`, store.PutOptions{TTL: time.Minute}))
		after := time.Now()
		raw, column := rawRow(t, st, db, table, "k")
		match := regexp.MustCompile(`^\{"expires":(\d+),"type":"mppx:expiring","value":\{"amount":"1"\}\}$`).FindStringSubmatch(raw)
		require.NotNil(t, match, "mppx's record shape, keys in its order: %s", raw)
		expires, err := strconv.ParseInt(match[1], 10, 64)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, expires, before.Add(time.Minute).UnixMilli())
		assert.LessOrEqual(t, expires, after.Add(time.Minute).UnixMilli()+1)
		assert.Equal(t, sql.NullFloat64{Float64: float64(expires), Valid: true}, column,
			"the expires column holds the record's expiry, as in mppx")

		// A value of the record's own shape is escaped, as mppx's escape does,
		// and never expires.
		const shaped = `{"expires":1,"type":"mppx:expiring","value":"inner"}`
		const escaped = `{"expires":8640000000000000,"type":"mppx:expiring","value":` + shaped + "}"
		require.NoError(t, st.Put(ctx, "shaped", shaped))
		raw, column = rawRow(t, st, db, table, "shaped")
		assert.Equal(t, escaped, raw)
		assert.False(t, column.Valid)
		require.NoError(t, update(ctx, st, "updated", func(string, bool) (store.Change, error) {
			return store.Change{Op: store.ChangeSet, Value: shaped}, nil
		}))
		raw, column = rawRow(t, st, db, table, "updated")
		assert.Equal(t, escaped, raw, "Update escapes it too")
		assert.False(t, column.Valid)

		// A value without a TTL, and a value that is not JSON, are stored as is.
		require.NoError(t, st.Put(ctx, "plain", `{"amount":"1"}`))
		raw, column = rawRow(t, st, db, table, "plain")
		assert.Equal(t, `{"amount":"1"}`, raw)
		assert.False(t, column.Valid)
		require.NoError(t, st.Put(ctx, "text", "v", store.PutOptions{TTL: time.Minute}))
		raw, column = rawRow(t, st, db, table, "text")
		assert.Equal(t, "v", raw)
		assert.True(t, column.Valid, "the expires column still expires it")
	})
}

func TestStoreReadsMppxExpiringRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	forEachBackend(t, func(t *testing.T, st *sqlstore.Store, db *sql.DB, table string) {
		live := time.Now().Add(time.Minute).UnixMilli()
		insertRow(t, st, db, table, "live", mppxRecord(live, `{"amount":"1"}`), float64(live))
		value, ok, err := st.Get(ctx, "live")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, `{"amount":"1"}`, value)
		require.NoError(t, update(ctx, st, "live", func(current string, ok bool) (store.Change, error) {
			assert.True(t, ok)
			assert.Equal(t, `{"amount":"1"}`, current, "Update sees the value, not the record")
			return store.Change{Op: store.ChangeSet, Value: `{"amount":"2"}`}, nil
		}))
		raw, column := rawRow(t, st, db, table, "live")
		assert.Equal(t, `{"amount":"2"}`, raw)
		assert.False(t, column.Valid, "ChangeSet replaces the expiry")

		// An expired record, with its expires column (as mppx writes it) or
		// without one.
		lapsed := time.Now().Add(-time.Second).UnixMilli()
		insertRow(t, st, db, table, "lapsed", mppxRecord(lapsed, `"v"`), float64(lapsed))
		insertRow(t, st, db, table, "lapsed-null", mppxRecord(lapsed, `"v"`), nil)
		for _, key := range []string{"lapsed", "lapsed-null"} {
			_, ok, err = st.Get(ctx, key)
			require.NoError(t, err)
			assert.False(t, ok, "%s reads as missing", key)
			require.NoError(t, update(ctx, st, key, func(_ string, ok bool) (store.Change, error) {
				assert.False(t, ok, "%s is missing to Update", key)
				return store.Change{Op: store.ChangeSet, Value: `"fresh"`}, nil
			}))
			value, ok, err = st.Get(ctx, key)
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, `"fresh"`, value, "ChangeSet replaces %s", key)
		}
		insertRow(t, st, db, table, "lapsed-claim", mppxRecord(lapsed, `"v"`), float64(lapsed))
		claimed, err := store.TryClaim(ctx, st, "lapsed-claim", time.Now().Add(time.Hour))
		require.NoError(t, err)
		assert.True(t, claimed, "an expired record does not block a claim")

		// mppx's escape of a value of the record's shape.
		const shaped = `{"expires":1,"type":"mppx:expiring","value":"inner"}`
		insertRow(t, st, db, table, "shaped", `{"expires":8640000000000000,"type":"mppx:expiring","value":`+shaped+"}", nil)
		value, ok, err = st.Get(ctx, "shaped")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, shaped, value)

		// Values written before records existed read unchanged.
		for i, old := range []string{`{"amount":"1"}`, "v"} {
			key := "old" + strconv.Itoa(i)
			insertRow(t, st, db, table, key, old, nil)
			value, ok, err = st.Get(ctx, key)
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, old, value)
		}
	})
}
