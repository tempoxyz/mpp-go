package chargeserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/store"
)

func TestClaimRefusesSecondClaim(t *testing.T) {
	t.Parallel()
	s := store.NewMemoryStore()
	i := &Intent{store: s}
	r := &reservation{expires: time.Now().Add(time.Hour), owner: "owner", lease: time.Now().Add(time.Minute)}
	challenge := mpp.ChallengeEcho{ID: "challenge"}
	require.NoError(t, i.claim(context.Background(), "key", r, "pi_123", challenge))
	assert.Equal(t, map[string]any{"expires": float64(r.expires.UnixMilli()), "type": recordServed}, storedRecord(t, s, "key"))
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

func TestUnsettledKeepsTheRecordsAccountAndExpiry(t *testing.T) {
	t.Parallel()
	s := store.NewMemoryStore()
	i := &Intent{store: s}
	expires := time.Now().Add(time.Hour)
	sdk := "recorded"
	reserved := chargeRecord{Expires: expires.UnixMilli(), Lease: time.Now().Add(time.Minute).UnixMilli(), Owner: "owner", SDK: &sdk, StripeAccount: "acct_B", Type: recordReserved}
	require.NoError(t, s.Put(context.Background(), "key", reserved.encode()))
	r := &reservation{expires: time.Now().Add(2 * time.Hour)}
	sent := "sent"
	err := i.unsettled(context.Background(), "key", r, "acct_A", &sent, mpp.ChallengeEcho{ID: "challenge"}, newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{PaymentIntent: "pi_123"}, nil))
	require.Error(t, err)
	assert.Equal(t, map[string]any{
		"expires":       float64(expires.UnixMilli()),
		"paymentIntent": "pi_123",
		"sdk":           "recorded",
		"stripeAccount": "acct_B",
		"type":          recordPending,
	}, storedRecord(t, s, "key"))
}

func TestUnsettledKeepsAnAccountThatIsNotAString(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := store.NewMemoryStore()
	i := &Intent{store: s}
	expires := time.Now().Add(time.Hour)
	stored := fmt.Sprintf(`{"expires":%d,"paymentIntent":"pi_legacy","stripeAccount":["acct_A"],"type":"mppx:stripe:pending"}`, expires.UnixMilli())
	require.NoError(t, s.Put(ctx, "key", stored))
	err := i.unsettled(ctx, "key", &reservation{expires: expires}, "", nil, mpp.ChallengeEcho{ID: "challenge"}, newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{}, nil))
	require.Error(t, err)
	assert.JSONEq(t, stored, storedValue(t, s, "key"))
}

func TestUnsettledRebuildsLostRecordFromThisRequest(t *testing.T) {
	t.Parallel()
	s := store.NewMemoryStore()
	i := &Intent{store: s}
	r := &reservation{expires: time.Now().Add(time.Hour), paymentIntent: "pi_123", stripeAccount: "acct_B"}
	sent := "sent"
	err := i.unsettled(context.Background(), "key", r, "acct_A", &sent, mpp.ChallengeEcho{ID: "challenge"}, statusError("pi_123", "processing", errors.New("read failed")))
	require.Error(t, err)
	record := storedRecord(t, s, "key")
	assert.Equal(t, "acct_A", record["stripeAccount"])
	assert.Equal(t, "pi_123", record["paymentIntent"])
	assert.Equal(t, "sent", record["sdk"])
}

func TestUnsettledLeavesServedRecord(t *testing.T) {
	t.Parallel()
	s := store.NewMemoryStore()
	i := &Intent{store: s}
	served := chargeRecord{Expires: time.Now().Add(time.Hour).UnixMilli(), Type: recordServed}.encode()
	require.NoError(t, s.Put(context.Background(), "key", served))
	r := &reservation{expires: time.Now().Add(time.Hour)}
	err := i.unsettled(context.Background(), "key", r, "", nil, mpp.ChallengeEcho{ID: "challenge"}, newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{}, nil))
	var pe *mpp.PaymentError
	require.ErrorAs(t, err, &pe)
	_, ok := pe.RetryAfter()
	assert.False(t, ok)
	assert.Equal(t, served, storedValue(t, s, "key"))
}

func TestReserveReplacesAnExpiredRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := store.NewMemoryStore()
	i := &Intent{store: s}
	expired := chargeRecord{Expires: time.Now().Add(-time.Second).UnixMilli(), Type: recordServed}.encode()
	require.NoError(t, s.Put(ctx, "key", expired))
	challengeExpires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	r, err := i.reserve(ctx, "key", "challenge", challengeExpires, "", "sdk")
	require.NoError(t, err)
	assert.NotEmpty(t, r.owner)
	record := storedRecord(t, s, "key")
	assert.Equal(t, recordReserved, record["type"])
	assert.Equal(t, r.owner, record["owner"])
}

func TestReserveTurnsLapsedReservationPending(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := store.NewMemoryStore()
	i := &Intent{store: s}
	expires := time.Now().Add(time.Hour).UnixMilli()
	sdk := "first"
	lapsed := chargeRecord{Expires: expires, Lease: time.Now().Add(-time.Second).UnixMilli(), Owner: "other", SDK: &sdk, StripeAccount: "acct_A", Type: recordReserved}
	require.NoError(t, s.Put(ctx, "key", lapsed.encode()))
	challengeExpires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	r, err := i.reserve(ctx, "key", "challenge", challengeExpires, "acct_A", "sdk")
	require.NoError(t, err)
	assert.Empty(t, r.owner)
	assert.Equal(t, "first", *r.sdk)
	assert.Equal(t, map[string]any{
		"expires":       float64(expires),
		"sdk":           "first",
		"stripeAccount": "acct_A",
		"type":          recordPending,
	}, storedRecord(t, s, "key"))
}

func TestReserveRefusesADeadlineThatPassed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := store.NewMemoryStore()
	i := &Intent{store: s}
	challengeExpires := time.Now().Add(-recordGrace - time.Second).UTC().Format(time.RFC3339)
	_, err := i.reserve(ctx, "key", "challenge", challengeExpires, "", "sdk")
	require.ErrorContains(t, err, "Payment is already being processed")
	_, exists, err := s.Get(ctx, "key")
	require.NoError(t, err)
	assert.False(t, exists)
}

func storedValue(t *testing.T, s store.Store, key string) string {
	t.Helper()
	value, exists, err := s.Get(context.Background(), key)
	require.NoError(t, err)
	require.True(t, exists)
	return value
}

func TestDropExpiredDeletesRecordOnceItExpires(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := store.NewMemoryStore()
	i := &Intent{store: s, inMemory: true}
	expires := time.Now().Add(50 * time.Millisecond)
	require.NoError(t, s.Put(ctx, "key", chargeRecord{Expires: expires.UnixMilli(), Type: recordPending}.encode()))
	i.dropExpired("key", expires)
	require.Eventually(t, func() bool {
		_, exists, err := s.Get(ctx, "key")
		return err == nil && !exists
	}, 5*time.Second, 10*time.Millisecond)
}

func TestParseRecordReadsNullSDKAsNone(t *testing.T) {
	t.Parallel()
	expires := time.Now().Add(time.Hour).UnixMilli()
	value, _ := json.Marshal(map[string]any{"expires": expires, "sdk": nil, "type": recordPending})
	record, ok := parseRecord(string(value), time.Now())
	require.True(t, ok)
	assert.Nil(t, record.SDK)
}
