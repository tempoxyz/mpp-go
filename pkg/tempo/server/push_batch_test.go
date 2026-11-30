package chargeserver

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// pushSplitRecipient receives the split of withPushSplit requests.
const pushSplitRecipient = "0x3c44cdddb6a900fa2b585dd299e03d12fa4293bc"

// pushTransfer is one transfer in a pushed transaction's receipt.
type pushTransfer struct {
	amount    int64
	memo      string
	recipient string
}

// withPushSplit returns request with a 0.10 split to pushSplitRecipient, so
// its primary transfer is 0.40.
func withPushSplit(request tempo.ChargeRequest) tempo.ChargeRequest {
	request.MethodDetails.Splits = []tempo.Split{{Amount: "100000", Recipient: pushSplitRecipient}}
	return request
}

// verifyPush verifies a hash credential for challenge whose transaction's
// receipt carries transfers, each with memo as a TransferWithMemo paired with
// its Transfer log.
func verifyPush(t *testing.T, request tempo.ChargeRequest, challenge *mpp.Challenge, transfers ...pushTransfer) error {
	t.Helper()
	signer, err := temposigner.NewSigner(testPrivateKey)
	require.NoError(t, err)
	sender := signer.Address().Hex()
	logs := make([]any, 0, len(transfers)*2)
	for _, transfer := range transfers {
		amount := big.NewInt(transfer.amount)
		logs = append(logs, transferLog(request.Currency, sender, transfer.recipient, amount, ""))
		if transfer.memo != "" {
			logs = append(logs, transferLog(request.Currency, sender, transfer.recipient, amount, transfer.memo))
		}
	}
	rpc := newMockRPC(request)
	rpc.receipts[testReceiptHash] = map[string]any{"status": "0x1", "logs": logs}
	credential := challenge.NewCredential(
		map[string]any{"type": "hash", "hash": testReceiptHash},
		mpp.WithCredentialSource("did:pkh:eip155:42431:"+sender),
	)
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	require.NoError(t, err)
	_, err = intent.Verify(context.Background(), credential, request.Map())
	return err
}

// buildChallenges returns two challenges for request with distinct IDs.
func buildChallenges(t *testing.T, request tempo.ChargeRequest) (*mpp.Challenge, *mpp.Challenge) {
	t.Helper()
	first := buildChallenge(t, request)
	second := mpptest.NewChallenge("secret-key", testRealm, tempo.MethodName, tempo.IntentCharge, request.Map(),
		mpp.WithExpires(mpp.ExpiresIn(10*time.Minute)))
	require.NotEqual(t, first.ID, second.ID)
	return first, second
}

func pushMemo(challenge *mpp.Challenge) string {
	return tempo.EncodeAttribution(testRealm, "", challenge.ID)
}

func TestChargeFlow_PushBatchIgnoresTransfersForOtherChallenges(t *testing.T) {
	request := buildRequest(t, false, nil)
	challenge, other := buildChallenges(t, request)
	mine := pushTransfer{amount: 500000, memo: pushMemo(challenge), recipient: testRecipient}
	theirs := pushTransfer{amount: 500000, memo: pushMemo(other), recipient: testRecipient}
	otherRealm := pushTransfer{amount: 500000, memo: tempo.EncodeAttribution("other.example.com", "", "other"), recipient: testRecipient}

	// Another challenge's transfer, before or after this one's, doesn't count
	// toward this challenge and doesn't cause a rejection.
	assert.NoError(t, verifyPush(t, request, challenge, theirs, mine))
	assert.NoError(t, verifyPush(t, request, challenge, mine, theirs))
	assert.NoError(t, verifyPush(t, request, challenge, otherRealm, mine))
	// Without this challenge's transfer, the other challenge's never pays it.
	err := verifyPush(t, request, challenge, theirs)
	require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	assert.ErrorContains(t, err, "memo is not bound to this challenge")
}

func TestChargeFlow_PushPrimaryMustCarryAttributionMemo(t *testing.T) {
	request := withPushSplit(buildRequest(t, false, nil))
	challenge := buildChallenge(t, request)
	// The attribution memo only on the split doesn't bind the payment.
	err := verifyPush(t, request, challenge,
		pushTransfer{amount: 400000, recipient: testRecipient},
		pushTransfer{amount: 100000, memo: pushMemo(challenge), recipient: pushSplitRecipient},
	)
	require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	assert.ErrorContains(t, err, "memo is not bound to this challenge")

	assert.NoError(t, verifyPush(t, request, challenge,
		pushTransfer{amount: 400000, memo: pushMemo(challenge), recipient: testRecipient},
		pushTransfer{amount: 100000, recipient: pushSplitRecipient},
	))
}

func TestChargeFlow_PushBatchSplitsMatchTheirOwnChallenge(t *testing.T) {
	request := withPushSplit(buildRequest(t, false, nil))
	first, second := buildChallenges(t, request)
	batch := []pushTransfer{
		{amount: 400000, memo: pushMemo(first), recipient: testRecipient},
		{amount: 100000, memo: pushMemo(first), recipient: pushSplitRecipient},
		{amount: 400000, memo: pushMemo(second), recipient: testRecipient},
		{amount: 100000, memo: pushMemo(second), recipient: pushSplitRecipient},
	}
	// Each challenge counts the split carrying its own memo, never the other's.
	assert.NoError(t, verifyPush(t, request, first, batch...))
	assert.NoError(t, verifyPush(t, request, second, batch...))

	// Only transfers carrying another challenge's attribution memo are
	// ignored: any other extra transfer is still rejected.
	err := verifyPush(t, request, first, append(batch[:2:2], pushTransfer{amount: 100000, recipient: pushSplitRecipient})...)
	require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	assert.ErrorContains(t, err, "does not satisfy the charge request")

	// The other challenge's split never counts, even when it's the only one.
	err = verifyPush(t, request, first,
		pushTransfer{amount: 400000, memo: pushMemo(first), recipient: testRecipient},
		pushTransfer{amount: 100000, memo: pushMemo(second), recipient: pushSplitRecipient},
	)
	require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	assert.ErrorContains(t, err, "memo is not bound to this challenge")
}

func TestChargeFlow_PushPlainSplitOnlyWhenBatchPaysNoOtherChallenge(t *testing.T) {
	request := withPushSplit(buildRequest(t, false, nil))
	first, second := buildChallenges(t, request)
	// One plain split shared by two challenges' primaries: once one hash
	// claim expired, the other challenge could count the same split again,
	// so neither accepts it.
	shared := []pushTransfer{
		{amount: 400000, memo: pushMemo(first), recipient: testRecipient},
		{amount: 400000, memo: pushMemo(second), recipient: testRecipient},
		{amount: 100000, recipient: pushSplitRecipient},
	}
	for _, challenge := range []*mpp.Challenge{first, second} {
		err := verifyPush(t, request, challenge, shared...)
		require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
		assert.ErrorContains(t, err, "memo is not bound to this challenge")
	}
	// The same holds for another realm's challenge in the batch.
	err := verifyPush(t, request, first,
		pushTransfer{amount: 400000, memo: pushMemo(first), recipient: testRecipient},
		pushTransfer{amount: 400000, memo: tempo.EncodeAttribution("other.example.com", "", "other"), recipient: testRecipient},
		pushTransfer{amount: 100000, recipient: pushSplitRecipient},
	)
	require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	// A plain split counts when the transaction pays no other challenge.
	assert.NoError(t, verifyPush(t, request, first, shared[0], shared[2]))
}

func TestBoundMemoMatcher(t *testing.T) {
	isBound := boundMemoMatcher(testRealm, "challenge-1")
	for name, tt := range map[string]struct {
		memo string
		want bool
	}{
		"bound":             {tempo.EncodeAttribution(testRealm, "", "challenge-1"), true},
		"bound with client": {tempo.EncodeAttribution(testRealm, "client.example", "challenge-1"), true},
		"bound upper case":  {"0x" + strings.ToUpper(strings.TrimPrefix(tempo.EncodeAttribution(testRealm, "", "challenge-1"), "0x")), true},
		"other challenge":   {tempo.EncodeAttribution(testRealm, "", "challenge-2"), false},
		"other realm":       {tempo.EncodeAttribution("other.example.com", "", "challenge-1"), false},
		"not attribution":   {serverMemo, false},
		"empty":             {"", false},
	} {
		assert.Equal(t, tt.want, isBound(tt.memo), name)
		want := tempo.VerifyAttributionServer(tt.memo, testRealm) && tempo.VerifyAttributionChallenge(tt.memo, "challenge-1")
		assert.Equal(t, want, isBound(tt.memo), name)
	}
	assert.False(t, boundMemoMatcher(testRealm, "")(tempo.EncodeAttribution(testRealm, "", "")))
}
