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
	"github.com/tempoxyz/mpp-go/pkg/store"
)

func TestClaimServesSuccessArrivingAfterItsRecordExpired(t *testing.T) {
	t.Parallel()
	i := &Intent{store: store.NewMemoryStore()}
	r := &reservation{expires: time.Now().Add(-time.Second), owner: "owner", lease: time.Now().Add(time.Minute)}
	challenge := mpp.ChallengeEcho{ID: "challenge"}
	require.NoError(t, i.claim(context.Background(), "key", r, "pi_123", challenge))
	// The marker it leaves refuses a copy.
	err := i.claim(context.Background(), "key", r, "pi_123", challenge)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
}

func storedRecord(t *testing.T, s store.Store, key string) map[string]any {
	t.Helper()
	value, exists, err := s.Get(context.Background(), key)
	require.NoError(t, err)
	require.True(t, exists)
	var record map[string]any
	require.NoError(t, json.Unmarshal([]byte(value), &record))
	return record
}

func TestUnsettledTakesPaymentIntentOnlyOnTheRecordsAccount(t *testing.T) {
	t.Parallel()
	s := store.NewMemoryStore()
	i := &Intent{store: s}
	expires := time.Now().Add(time.Hour)
	// A newer request reserved the Credential on another account after the
	// record this request read was released.
	newer := chargeRecord{Expires: expires.UnixMilli(), Lease: time.Now().Add(time.Minute).UnixMilli(), Owner: "newer", StripeAccount: "acct_B", Type: recordReserved}
	require.NoError(t, s.Put(context.Background(), "key", newer.encode()))
	stale := &reservation{expires: expires, stripeAccount: "acct_A"}
	err := i.unsettled(context.Background(), "key", stale, nil, mpp.ChallengeEcho{ID: "challenge"}, newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{PaymentIntent: "pi_old"}, nil))
	require.Error(t, err)
	record := storedRecord(t, s, "key")
	assert.Equal(t, recordPending, record["type"])
	assert.Equal(t, "acct_B", record["stripeAccount"])
	assert.NotContains(t, record, "paymentIntent")
}

func TestUnsettledRebuildsLostRecordOnTheChargesAccount(t *testing.T) {
	t.Parallel()
	s := store.NewMemoryStore()
	i := &Intent{store: s}
	// Recovering a charge on acct_A whose record disappeared meanwhile.
	r := &reservation{expires: time.Now().Add(time.Hour), paymentIntent: "pi_123", stripeAccount: "acct_A"}
	err := i.unsettled(context.Background(), "key", r, nil, mpp.ChallengeEcho{ID: "challenge"}, statusError("pi_123", "processing", errors.New("read failed")))
	require.Error(t, err)
	record := storedRecord(t, s, "key")
	assert.Equal(t, "acct_A", record["stripeAccount"])
	assert.Equal(t, "pi_123", record["paymentIntent"])
}

func TestReserveAnswersAnExpiredRecordAsExpired(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := store.NewMemoryStore()
	i := &Intent{store: s}
	expired := chargeRecord{Expires: time.Now().Add(-time.Second).UnixMilli(), Type: recordPending}.encode()
	require.NoError(t, s.Put(ctx, "key", expired))
	challengeExpires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	_, err := i.reserve(ctx, "key", challengeExpires, "", "sdk")
	assert.True(t, errors.Is(err, mpp.ErrorTypePaymentExpired), "err = %v", err)
	assert.Equal(t, expired, storedValue(t, s, "key"), "the record is left as stored")
}

func storedValue(t *testing.T, s store.Store, key string) string {
	t.Helper()
	value, exists, err := s.Get(context.Background(), key)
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
