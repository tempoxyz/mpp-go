package chargeserver

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

func TestClaimServesSuccessArrivingAfterItsRecordExpired(t *testing.T) {
	t.Parallel()
	i := &Intent{store: newMemoryStore()}
	r := &reservation{expires: time.Now().Add(-time.Second), owner: "owner", lease: time.Now().Add(time.Minute)}
	challenge := mpp.ChallengeEcho{ID: "challenge"}
	require.NoError(t, i.claim(context.Background(), "key", r, "pi_123", challenge))
	// The marker it leaves refuses a copy.
	err := i.claim(context.Background(), "key", r, "pi_123", challenge)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
}

func storedRecord(t *testing.T, store Store, key string) map[string]any {
	t.Helper()
	value, exists, err := store.Get(context.Background(), key)
	require.NoError(t, err)
	require.True(t, exists)
	var record map[string]any
	require.NoError(t, json.Unmarshal([]byte(value), &record))
	return record
}

func TestUnsettledTakesPaymentIntentOnlyOnTheRecordsAccount(t *testing.T) {
	t.Parallel()
	store := newMemoryStore()
	i := &Intent{store: store}
	expires := time.Now().Add(time.Hour)
	// A newer request reserved the Credential on another account after the
	// record this request read was released.
	newer := chargeRecord{Expires: expires.UnixMilli(), Lease: time.Now().Add(time.Minute).UnixMilli(), Owner: "newer", StripeAccount: "acct_B", Type: recordReserved}
	require.NoError(t, store.Put(context.Background(), "key", newer.encode()))
	stale := &reservation{expires: expires, stripeAccount: "acct_A"}
	err := i.unsettled(context.Background(), "key", stale, nil, mpp.ChallengeEcho{ID: "challenge"}, newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{PaymentIntent: "pi_old"}, nil))
	require.Error(t, err)
	record := storedRecord(t, store, "key")
	assert.Equal(t, recordPending, record["type"])
	assert.Equal(t, "acct_B", record["stripeAccount"])
	assert.NotContains(t, record, "paymentIntent")
}

func TestUnsettledRebuildsLostRecordOnTheChargesAccount(t *testing.T) {
	t.Parallel()
	store := newMemoryStore()
	i := &Intent{store: store}
	// Recovering a charge on acct_A whose record disappeared meanwhile.
	r := &reservation{expires: time.Now().Add(time.Hour), paymentIntent: "pi_123", stripeAccount: "acct_A"}
	err := i.unsettled(context.Background(), "key", r, nil, mpp.ChallengeEcho{ID: "challenge"}, statusError("pi_123", "processing", errors.New("read failed")))
	require.Error(t, err)
	record := storedRecord(t, store, "key")
	assert.Equal(t, "acct_A", record["stripeAccount"])
	assert.Equal(t, "pi_123", record["paymentIntent"])
}

// pausingStore runs pause once, after the Get it is set for has read the
// key, as if that request stalled there.
type pausingStore struct {
	*memoryStore
	pause func()
}

func (s *pausingStore) Get(ctx context.Context, key string) (string, bool, error) {
	value, exists, err := s.memoryStore.Get(ctx, key)
	if pause := s.pause; pause != nil {
		s.pause = nil
		pause()
	}
	return value, exists, err
}

func TestReserveKeepsRecordStoredAfterTheExpiredOneItRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := &pausingStore{memoryStore: newMemoryStore()}
	i := &Intent{store: store}
	expired := chargeRecord{Expires: time.Now().Add(-time.Second).UnixMilli(), Type: recordPending}
	require.NoError(t, store.Put(ctx, "key", expired.encode()))
	expires := time.Now().Add(time.Hour)
	// While this copy of the Credential stalls after reading the expired
	// record, another copy deletes it, reserves the charge and leaves it
	// pending with its PaymentIntent.
	store.pause = func() {
		other, err := i.reserve(ctx, "key", expires, "", "sdk")
		require.NoError(t, err)
		require.NotEmpty(t, other.owner)
		pending := chargeRecord{Expires: expires.UnixMilli(), PaymentIntent: "pi_123", SDK: other.sdk, Type: recordPending}
		require.NoError(t, store.Put(ctx, "key", pending.encode()))
	}
	r, err := i.reserve(ctx, "key", expires, "", "sdk")
	require.NoError(t, err)
	assert.Empty(t, r.owner, "recovers the pending charge")
	assert.Equal(t, "pi_123", r.paymentIntent)
	record := storedRecord(t, store, "key")
	assert.Equal(t, recordPending, record["type"])
	assert.Equal(t, "pi_123", record["paymentIntent"])
}

func TestReserveReplacesAnExpiredRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemoryStore()
	i := &Intent{store: store}
	expired := chargeRecord{Expires: time.Now().Add(-time.Second).UnixMilli(), Type: recordServed}
	require.NoError(t, store.Put(ctx, "key", expired.encode()))
	r, err := i.reserve(ctx, "key", time.Now().Add(time.Hour), "", "sdk")
	require.NoError(t, err)
	assert.NotEmpty(t, r.owner)
	assert.Equal(t, recordReserved, storedRecord(t, store, "key")["type"])
}

// failingDeleteStore fails its first Delete.
type failingDeleteStore struct {
	*memoryStore
	failed bool
}

func (s *failingDeleteStore) Delete(ctx context.Context, key string) error {
	if !s.failed {
		s.failed = true
		return errors.New("store unavailable")
	}
	return s.memoryStore.Delete(ctx, key)
}

func TestReserveReplacesAnExpiredRecordAfterAFailedDeleteOnceItsClaimLapses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := &failingDeleteStore{memoryStore: newMemoryStore()}
	i := &Intent{store: store}
	expired := chargeRecord{Expires: time.Now().Add(-time.Second).UnixMilli(), Type: recordPending}.encode()
	require.NoError(t, store.Put(ctx, "key", expired))
	expires := time.Now().Add(time.Hour)
	_, err := i.reserve(ctx, "key", expires, "", "sdk")
	require.Error(t, err, "the delete failed")
	// While the failed request's claim stands, no other request deletes the
	// record.
	_, err = i.reserve(ctx, "key", expires, "", "sdk")
	require.Error(t, err)
	assert.Equal(t, expired, storedValue(t, store, "key"))
	// Once its lease runs out, the next request claims the record instead.
	marker := expiredKey("key", expired, 0)
	lapsed := chargeRecord{Expires: time.Now().Add(-time.Second).UnixMilli(), Lease: time.Now().Add(-time.Second).UnixMilli(), Owner: "other", Type: recordReserved}
	require.NoError(t, store.Put(ctx, marker, lapsed.encode()))
	r, err := i.reserve(ctx, "key", expires, "", "sdk")
	require.NoError(t, err)
	assert.NotEmpty(t, r.owner)
	assert.Equal(t, recordReserved, storedRecord(t, store, "key")["type"])
}

func TestClearExpiredLeavesANewerRecordAfterAClaimLapses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemoryStore()
	i := &Intent{store: store}
	expired := chargeRecord{Expires: time.Now().Add(-time.Second).UnixMilli(), Type: recordPending}.encode()
	// Another request claimed the expired record, deleted it and stored a
	// newer one, and its claim has since lapsed.
	lapsed := chargeRecord{Expires: time.Now().Add(-time.Second).UnixMilli(), Lease: time.Now().Add(-time.Second).UnixMilli(), Owner: "other", Type: recordReserved}
	require.NoError(t, store.Put(ctx, expiredKey("key", expired, 0), lapsed.encode()))
	newer := chargeRecord{Expires: time.Now().Add(time.Hour).UnixMilli(), PaymentIntent: "pi_123", Type: recordPending}.encode()
	require.NoError(t, store.Put(ctx, "key", newer))
	// A request that read the expired record before then claims it.
	cleared, err := i.clearExpired(ctx, "key", expired, "owner")
	require.NoError(t, err)
	assert.False(t, cleared)
}

func storedValue(t *testing.T, store Store, key string) string {
	t.Helper()
	value, exists, err := store.Get(context.Background(), key)
	require.NoError(t, err)
	require.True(t, exists)
	return value
}

func TestParseRecordReadsNullSDKAsNone(t *testing.T) {
	t.Parallel()
	expires := time.Now().Add(time.Hour).UnixMilli()
	value, _ := json.Marshal(map[string]any{"expires": expires, "sdk": nil, "type": recordPending})
	record, ok := parseRecord(string(value), time.Now())
	require.True(t, ok)
	assert.Nil(t, record.SDK)
}
