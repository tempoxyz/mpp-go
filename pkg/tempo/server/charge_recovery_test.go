package chargeserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentreplay"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/zone"
)

const recoverySecret = "test-secret-key-minimum-32-byte-secret"

// recoverySetup serves a paid route whose responses a test drops by
// sending the same Credential again, as a client does after a lost response.
type recoverySetup struct {
	rpc       *mockRPC
	store     *tempo.MemoryStore
	payment   *server.Mpp
	successes int
}

func newRecoverySetup(t *testing.T, opts ...server.Option) *recoverySetup {
	t.Helper()
	rpc := newMockRPC(buildRequest(t, false, nil))
	store := tempo.NewMemoryStore()
	method, err := New(Config{RPC: rpc, Store: store, Recipient: testRecipient, Currencies: []string{testCurrency}, ChainID: 42431})
	require.NoError(t, err)
	s := &recoverySetup{rpc: rpc, store: store}
	opts = append([]server.Option{server.WithEvents(server.Events{
		PaymentSucceeded: func(context.Context, *mpp.Credential, *mpp.Receipt) { s.successes++ },
	})}, opts...)
	s.payment, err = server.New(method, testRealm, recoverySecret, opts...)
	require.NoError(t, err)
	return s
}

// charge runs the route for one request.
func (s *recoverySetup) charge(method, target, body, authorization, expires string) (*server.ChargeResult, error) {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, "https://api.example.com"+target, reader)
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	return s.payment.ChargeRequest(r, server.ChargeParams{Amount: "0.50", Expires: expires})
}

// credential gets a Challenge for the request and pays it with a
// transaction credential.
func (s *recoverySetup) credential(t *testing.T, method, target, body, expires string) *mpp.Credential {
	t.Helper()
	result, err := s.charge(method, target, body, "", expires)
	require.NoError(t, err)
	require.True(t, result.IsChallenge())
	credential, err := newClientMethod(t, s.rpc, tempo.CredentialTypeTransaction).CreateCredential(context.Background(), result.Challenge)
	require.NoError(t, err)
	return credential
}

// paid runs the request with credential and requires it to be served.
func (s *recoverySetup) paid(t *testing.T, method, target, body string, credential *mpp.Credential) *mpp.Receipt {
	t.Helper()
	result, err := s.charge(method, target, body, mpptest.FormatCredential(credential), "")
	require.NoError(t, err)
	require.False(t, result.IsChallenge())
	require.NotNil(t, result.Receipt)
	return result.Receipt
}

// rejected runs the request with credential and returns its error.
func (s *recoverySetup) rejected(t *testing.T, method, target, body string, credential *mpp.Credential) error {
	t.Helper()
	result, err := s.charge(method, target, body, mpptest.FormatCredential(credential), "")
	require.Error(t, err)
	require.True(t, result.IsChallenge())
	return err
}

func (s *recoverySetup) settledRecord(t *testing.T, credential *mpp.Credential) (settledRecord, bool) {
	t.Helper()
	key, ok := settledStoreKey(credential)
	require.True(t, ok)
	value, exists, err := s.store.Get(context.Background(), key)
	require.NoError(t, err)
	var record settledRecord
	if exists {
		require.NoError(t, json.Unmarshal([]byte(value), &record))
	}
	return record, exists
}

func TestChargeRecovery_LostResponseRecoversOnce(t *testing.T) {
	s := newRecoverySetup(t)
	credential := s.credential(t, http.MethodGet, "/paid", "", "")

	first := s.paid(t, http.MethodGet, "/paid", "", credential)
	record, exists := s.settledRecord(t, credential)
	require.True(t, exists)
	assert.Equal(t, credential.Challenge.ID, record.ChallengeID)

	// The response was lost: the same Credential sent again gets the same
	// Receipt without a second broadcast or success event.
	second := s.paid(t, http.MethodGet, "/paid", "", credential)
	assert.Equal(t, first.Reference, second.Reference)
	assert.Len(t, s.rpc.sentRawTxs, 1)
	assert.Equal(t, 1, s.successes)
	_, exists = s.settledRecord(t, credential)
	assert.False(t, exists, "the replay uses the record")

	err := s.rejected(t, http.MethodGet, "/paid", "", credential)
	assert.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
	assert.Len(t, s.rpc.sentRawTxs, 1)
}

func TestChargeRecovery_DifferentURLNotRecovered(t *testing.T) {
	s := newRecoverySetup(t)
	credential := s.credential(t, http.MethodGet, "/paid?item=1", "", "")
	first := s.paid(t, http.MethodGet, "/paid?item=1", "", credential)

	// Same route scope, another resource.
	err := s.rejected(t, http.MethodGet, "/paid?item=2", "", credential)
	assert.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)

	again := s.paid(t, http.MethodGet, "/paid?item=1", "", credential)
	assert.Equal(t, first.Reference, again.Reference)
}

func TestChargeRecovery_PostWithoutDigestNotRecovered(t *testing.T) {
	s := newRecoverySetup(t)
	credential := s.credential(t, http.MethodPost, "/paid", "", "")
	s.paid(t, http.MethodPost, "/paid", "", credential)
	_, exists := s.settledRecord(t, credential)
	assert.False(t, exists, "no recovery record for a request it cannot apply to")

	err := s.rejected(t, http.MethodPost, "/paid", "", credential)
	assert.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
}

func TestChargeRecovery_PostWithDigestRecovered(t *testing.T) {
	s := newRecoverySetup(t)
	body := `{"item":1}`
	credential := s.credential(t, http.MethodPost, "/paid", body, "")
	require.NotEmpty(t, credential.Challenge.Digest)
	first := s.paid(t, http.MethodPost, "/paid", body, credential)

	err := s.rejected(t, http.MethodPost, "/paid", `{"item":2}`, credential)
	assert.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)

	again := s.paid(t, http.MethodPost, "/paid", body, credential)
	assert.Equal(t, first.Reference, again.Reference)
	assert.Len(t, s.rpc.sentRawTxs, 1)
}

func TestChargeRecovery_OtherSourceRejectedAndRecordKept(t *testing.T) {
	s := newRecoverySetup(t)
	credential := s.credential(t, http.MethodGet, "/paid", "", "")
	first := s.paid(t, http.MethodGet, "/paid", "", credential)

	other := *credential
	other.Source = "did:pkh:eip155:42431:0x0000000000000000000000000000000000000001"
	s.rejected(t, http.MethodGet, "/paid", "", &other)
	_, exists := s.settledRecord(t, credential)
	assert.True(t, exists)

	again := s.paid(t, http.MethodGet, "/paid", "", credential)
	assert.Equal(t, first.Reference, again.Reference)
}

func TestChargeRecovery_AfterExpiry(t *testing.T) {
	s := newRecoverySetup(t)
	expires := time.Now().Add(2 * time.Second)
	formatted := expires.UTC().Format(time.RFC3339Nano)
	within := s.credential(t, http.MethodGet, "/a", "", formatted)
	past := s.credential(t, http.MethodGet, "/b", "", formatted)
	first := s.paid(t, http.MethodGet, "/a", "", within)
	s.paid(t, http.MethodGet, "/b", "", past)
	require.Len(t, s.rpc.sentRawTxs, 2)

	// Past the redemption window: the record expired.
	key, _ := settledStoreKey(past)
	record, exists := s.settledRecord(t, past)
	require.True(t, exists)
	record.Expires = time.Now().Add(-time.Second).UnixMilli()
	value, err := json.Marshal(record)
	require.NoError(t, err)
	require.NoError(t, s.store.Put(context.Background(), key, string(value)))

	time.Sleep(time.Until(expires) + 100*time.Millisecond)

	// Within the window, the expired Challenge's Credential recovers once.
	again := s.paid(t, http.MethodGet, "/a", "", within)
	assert.Equal(t, first.Reference, again.Reference)
	err = s.rejected(t, http.MethodGet, "/a", "", within)
	assert.ErrorIs(t, err, mpp.ErrorTypePaymentExpired)

	err = s.rejected(t, http.MethodGet, "/b", "", past)
	assert.ErrorIs(t, err, mpp.ErrorTypePaymentExpired)
	_, exists = s.settledRecord(t, past)
	assert.False(t, exists, "an expired record is deleted when read")

	assert.Len(t, s.rpc.sentRawTxs, 2)
	assert.Equal(t, 2, s.successes)
}

func TestChargeRecovery_SponsoredUnderTighterFeePolicy(t *testing.T) {
	rpc := newMockRPC(buildRequest(t, true, nil))
	store := tempo.NewMemoryStore()
	newPayment := func(policy *FeePayerPolicy) *server.Mpp {
		method, err := New(Config{
			RPC: rpc, Store: store, Recipient: testRecipient, Currencies: []string{testCurrency}, ChainID: 42431,
			FeePayerPrivateKey: feePayerKey, FeePayerPolicy: policy,
		})
		require.NoError(t, err)
		payment, err := server.New(method, testRealm, recoverySecret)
		require.NoError(t, err)
		return payment
	}
	s := &recoverySetup{rpc: rpc, store: store, payment: newPayment(nil)}
	credential := s.credential(t, http.MethodGet, "/paid", "", "")
	first := s.paid(t, http.MethodGet, "/paid", "", credential)

	// A replica sharing the Store now sponsors less than the settled
	// transaction declared: the same Credential still recovers its Receipt.
	s.payment = newPayment(&FeePayerPolicy{MaxTotalFee: big.NewInt(1)})
	again := s.paid(t, http.MethodGet, "/paid", "", credential)
	assert.Equal(t, first.Reference, again.Reference)
	assert.Len(t, rpc.sentRawTxs, 1)

	// A new transaction is held to the tighter policy.
	other := s.credential(t, http.MethodGet, "/paid", "", "")
	err := s.rejected(t, http.MethodGet, "/paid", "", other)
	assert.ErrorContains(t, err, "sponsor policy")
}

func TestChargeRecovery_ChallengeWithoutNonceNotRecovered(t *testing.T) {
	s := newRecoverySetup(t, server.WithChallengeNonce(false))
	credential := s.credential(t, http.MethodGet, "/paid", "", "")
	s.paid(t, http.MethodGet, "/paid", "", credential)
	_, exists := s.settledRecord(t, credential)
	assert.False(t, exists)

	err := s.rejected(t, http.MethodGet, "/paid", "", credential)
	assert.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
}

func TestSaveSettledExpiresWithTheRedemptionWindow(t *testing.T) {
	ctx := context.Background()
	recording := newRecordingStore()
	intent, err := NewIntent(IntentConfig{Store: recording})
	require.NoError(t, err)
	request := paymentreplay.Request{Method: "GET", URL: "api.example.com/paid"}
	credential := &mpp.Credential{
		Challenge: mpp.ChallengeEcho{ID: "challenge", Expires: mpp.ExpiresIn(time.Minute)},
		Payload:   map[string]any{"type": "hash", "hash": testReceiptHash},
	}
	intent.saveSettled(ctx, credential, request, mpp.Success(tempo.MethodName, testReceiptHash))
	require.Len(t, recording.putOptions, 1)
	require.Len(t, recording.putOptions[0], 1)
	assert.InDelta(t, (time.Minute + zone.RedemptionGrace).Seconds(), recording.putOptions[0][0].TTL.Seconds(), 5,
		"the record is put with a TTL ending at the redemption window, as mppx's put with ttlMs")
	assert.Equal(t, []bool{true}, recording.putOwnExpiry, "the record keeps its own expiry, as mppx's ownExpiry")

	lapsed := *credential
	lapsed.Challenge.ID = "lapsed"
	lapsed.Challenge.Expires = time.Now().Add(-zone.RedemptionGrace - time.Minute).UTC().Format(time.RFC3339)
	intent.saveSettled(ctx, &lapsed, request, mpp.Success(tempo.MethodName, testReceiptHash))
	assert.Len(t, recording.putOptions, 1, "a record past its window is not written")
}

func TestTakeSettledPaymentChecksChallengeAndRequest(t *testing.T) {
	ctx := context.Background()
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore()})
	require.NoError(t, err)
	credential := &mpp.Credential{
		Challenge: mpp.ChallengeEcho{ID: "challenge", Expires: mpp.ExpiresIn(time.Minute)},
		Payload:   map[string]any{"type": "hash", "hash": testReceiptHash},
	}
	request := paymentreplay.Request{Method: "GET", URL: "api.example.com/paid"}
	intent.saveSettled(ctx, credential, request, mpp.Success(tempo.MethodName, testReceiptHash))

	assert.Nil(t, intent.TakeSettledPayment(ctx, credential, paymentreplay.Request{Method: "HEAD", URL: "api.example.com/paid"}))
	otherChallenge := *credential
	otherChallenge.Challenge.ID = "other"
	assert.Nil(t, intent.TakeSettledPayment(ctx, &otherChallenge, request))
	receipt := intent.TakeSettledPayment(ctx, credential, request)
	require.NotNil(t, receipt)
	assert.Equal(t, testReceiptHash, receipt.Reference)
	assert.Nil(t, intent.TakeSettledPayment(ctx, credential, request))
}

// A server on an earlier release, sharing the Store, recovers a settled
// payment by claiming the record's ":used" key with PutIfAbsent and then
// deleting the record. Taking the record claims that key too, so the
// payment is recovered once whichever server runs first.
func TestTakeSettledPaymentHonorsEarlierReleaseUseKey(t *testing.T) {
	ctx := context.Background()
	request := paymentreplay.Request{Method: "GET", URL: "api.example.com/paid"}
	credential := &mpp.Credential{
		Challenge: mpp.ChallengeEcho{ID: "challenge", Expires: mpp.ExpiresIn(time.Minute)},
		Payload:   map[string]any{"type": "hash", "hash": testReceiptHash},
	}
	key, ok := settledStoreKey(credential)
	require.True(t, ok)

	t.Run("earlier release claimed first", func(t *testing.T) {
		st := tempo.NewMemoryStore()
		intent, err := NewIntent(IntentConfig{Store: st})
		require.NoError(t, err)
		intent.saveSettled(ctx, credential, request, mpp.Success(tempo.MethodName, testReceiptHash))
		// The earlier release's claim, before it deletes the record.
		require.NoError(t, st.Put(ctx, key+":used", credential.Challenge.ID))

		assert.Nil(t, intent.TakeSettledPayment(ctx, credential, request))
		// The earlier release that claimed the use key deletes the record.
		_, exists, err := st.Get(ctx, key)
		require.NoError(t, err)
		assert.True(t, exists, "the record is left to the earlier release")
	})

	t.Run("this release claims first", func(t *testing.T) {
		st := tempo.NewMemoryStore()
		intent, err := NewIntent(IntentConfig{Store: st})
		require.NoError(t, err)
		intent.saveSettled(ctx, credential, request, mpp.Success(tempo.MethodName, testReceiptHash))

		require.NotNil(t, intent.TakeSettledPayment(ctx, credential, request))
		// An earlier release that read the record before it was deleted
		// finds the use key taken, so its PutIfAbsent recovers nothing.
		_, used, err := st.Get(ctx, key+":used")
		require.NoError(t, err)
		assert.True(t, used, "the use key is claimed")
	})
}

// A Store error on the use-key claim leaves the record in place, so a later
// retry of the same Credential still recovers its Receipt.
func TestTakeSettledPaymentKeepsRecordWhenUseClaimFails(t *testing.T) {
	ctx := context.Background()
	request := paymentreplay.Request{Method: "GET", URL: "api.example.com/paid"}
	credential := &mpp.Credential{
		Challenge: mpp.ChallengeEcho{ID: "challenge", Expires: mpp.ExpiresIn(time.Minute)},
		Payload:   map[string]any{"type": "hash", "hash": testReceiptHash},
	}
	key, ok := settledStoreKey(credential)
	require.True(t, ok)
	st := &failNthClaimStore{MemoryStore: tempo.NewMemoryStore(), failOn: 1}
	intent, err := NewIntent(IntentConfig{Store: st})
	require.NoError(t, err)
	intent.saveSettled(ctx, credential, request, mpp.Success(tempo.MethodName, testReceiptHash))
	saved, exists, err := st.Get(ctx, key)
	require.NoError(t, err)
	require.True(t, exists)

	assert.Nil(t, intent.TakeSettledPayment(ctx, credential, request), "a failed claim recovers nothing")
	restored, exists, err := st.Get(ctx, key)
	require.NoError(t, err)
	require.True(t, exists, "the record is kept")
	assert.Equal(t, saved, restored)

	receipt := intent.TakeSettledPayment(ctx, credential, request)
	require.NotNil(t, receipt, "a retry recovers the Receipt")
	assert.Equal(t, testReceiptHash, receipt.Reference)
	assert.Nil(t, intent.TakeSettledPayment(ctx, credential, request), "the replay is used once")
}

// A use-key claim that commits but reports an error is told apart from a
// failed one by reading the use key back: it holds this release's marker, so
// the Receipt is still recovered, once.
func TestTakeSettledPaymentRecoversAfterClaimCommittedWithError(t *testing.T) {
	ctx := context.Background()
	request := paymentreplay.Request{Method: "GET", URL: "api.example.com/paid"}
	credential := &mpp.Credential{
		Challenge: mpp.ChallengeEcho{ID: "challenge", Expires: mpp.ExpiresIn(time.Minute)},
		Payload:   map[string]any{"type": "hash", "hash": testReceiptHash},
	}
	key, ok := settledStoreKey(credential)
	require.True(t, ok)
	st := &committedClaimErrorStore{MemoryStore: tempo.NewMemoryStore()}
	intent, err := NewIntent(IntentConfig{Store: st})
	require.NoError(t, err)
	intent.saveSettled(ctx, credential, request, mpp.Success(tempo.MethodName, testReceiptHash))

	receipt := intent.TakeSettledPayment(ctx, credential, request)
	require.NotNil(t, receipt, "the committed claim recovers the Receipt")
	assert.Equal(t, testReceiptHash, receipt.Reference)
	_, used, err := st.Get(ctx, key+":used")
	require.NoError(t, err)
	assert.True(t, used, "the use key is claimed")
	assert.Nil(t, intent.TakeSettledPayment(ctx, credential, request), "the replay is used once")
}

// committedClaimErrorStore commits its first replay claim and then reports
// an error, as when a store's reply is lost after the write.
type committedClaimErrorStore struct {
	*tempo.MemoryStore
	calls int
}

func (s *committedClaimErrorStore) TryClaim(ctx context.Context, key string, expires time.Time, owner ...string) (bool, error) {
	s.calls++
	claimed, err := s.MemoryStore.TryClaim(ctx, key, expires, owner...)
	if s.calls == 1 && err == nil && claimed {
		return false, errors.New("store reply lost")
	}
	return claimed, err
}

// Without ExpireReplayKeys the use key is claimed forever, as earlier
// releases did, so the claim needs no expiring Store command (SET PXAT needs
// Redis 6.2); with it, the claim expires with the record.
func TestTakeSettledPaymentUseKeyExpiry(t *testing.T) {
	ctx := context.Background()
	request := paymentreplay.Request{Method: "GET", URL: "api.example.com/paid"}
	credential := &mpp.Credential{
		Challenge: mpp.ChallengeEcho{ID: "challenge", Expires: mpp.ExpiresIn(time.Minute)},
		Payload:   map[string]any{"type": "hash", "hash": testReceiptHash},
	}
	key, ok := settledStoreKey(credential)
	require.True(t, ok)
	for _, expire := range []bool{false, true} {
		st := &expiringRecordingStore{MemoryStore: tempo.NewMemoryStore(), expiries: map[string]time.Time{}}
		intent, err := NewIntent(IntentConfig{Store: st, ExpireReplayKeys: expire})
		require.NoError(t, err)
		intent.saveSettled(ctx, credential, request, mpp.Success(tempo.MethodName, testReceiptHash))
		require.NotNil(t, intent.TakeSettledPayment(ctx, credential, request))
		if expire {
			assert.Empty(t, st.forever)
			assert.WithinDuration(t, time.Now().Add(time.Minute+zone.RedemptionGrace), st.expiries[key+":used"], 5*time.Second)
		} else {
			assert.Equal(t, []string{key + ":used"}, st.forever)
		}
	}
}
