package chargeserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	"github.com/tempoxyz/tempo-go/pkg/keychain"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

func TestChargeFlow_TransactionCredentialReservesHashBeforeBroadcast(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	rpc.onSend = func(raw string) (string, map[string]any, error) {
		tx, err := deserializeTestTx(raw)
		if err != nil {
			return "", nil, err
		}
		sender, err := tempotx.VerifySignature(tx)
		if err != nil {
			return "", nil, err
		}
		hash, err := tempotx.ComputeHash(raw)
		if err != nil {
			return "", nil, err
		}
		return hash.Hex(), buildReceipt(raw, request, sender), nil
	}
	clientMethod := newClientMethod(t, rpc, tempo.CredentialTypeTransaction)
	challenge := buildChallenge(t, request)

	credential, err := clientMethod.CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}
	{

		_, err := intent.Verify(ctx, credential, request.Map())
		if !assert.NoErrorf(t, err,
			"first Verify() error = %v", err) {
			return
		}
	}
	if !assert.Lenf(t, rpc.sentRawTxs, 1,
		"expected 1 broadcast after first Verify(), got %d", len(rpc.sentRawTxs)) {
		return
	}
	{

		_, err := intent.Verify(ctx, credential, request.Map())
		if !assert.ErrorContains(t, err, "transaction hash already used") {
			return
		}
	}
	if !assert.Lenf(t, rpc.sentRawTxs, 1,
		"expected no second broadcast, got %d", len(rpc.sentRawTxs)) {
		return
	}

}

func TestChargeFlow_TransactionCredentialRetrySettlesOwnIncludedBroadcast(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	failReceiptFetch := true
	rpc.onGetReceipt = func(hash string) (*temporpc.JSONRPCResponse, error) {
		// Fail the first receipt read after the broadcast.
		if failReceiptFetch && len(rpc.sentRawTxs) > 0 {
			failReceiptFetch = false
			return nil, fmt.Errorf("temporary receipt rpc failure")
		}
		return &temporpc.JSONRPCResponse{Result: rpc.receipts[hash]}, nil
	}
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	require.NoError(t, err)

	// The node accepted the transaction, but its receipt could not be read:
	// the outcome is unknown and the credential must stay usable.
	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorContains(t, err, "outcome is unknown")
	require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
	require.ErrorContains(t, err, "Check the original transaction on chain")
	require.Len(t, rpc.sentRawTxs, 1)

	// The transaction was included in the meantime. This server recorded
	// broadcasting it for this challenge, so the retry settles from its
	// receipt without simulating or re-broadcasting, and only once.
	rpc.onCall = drainedBalanceCall
	receipt, err := intent.Verify(ctx, credential, request.Map())
	require.NoError(t, err)
	assert.Equal(t, mustTxHash(rpc.sentRawTxs[0]), receipt.Reference)
	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
	require.ErrorContains(t, err, "transaction hash already used")
	assert.Len(t, rpc.sentRawTxs, 1)
}

// A retry of this server's own broadcast fails verification once a hash
// payment counted its transfer, as mppx's "a claimed transfer during
// recovery". Any other claim, record or receipt leaves it a replay.
func TestChargeFlow_OwnBroadcastCountedByHashPayment(t *testing.T) {
	for _, tc := range []struct {
		name string
		// prepare changes the state left by the hash payment.
		prepare func(t *testing.T, st *tempo.MemoryStore, rpc *mockRPC, hash string)
		failed  bool
	}{
		{name: "hash payment", failed: true},
		{name: "transaction attempt", prepare: func(t *testing.T, st *tempo.MemoryStore, _ *mockRPC, hash string) {
			key := tempo.ChargeStoreKey(hash)
			require.NoError(t, st.Delete(context.Background(), key))
			claimed, err := store.TryClaim(context.Background(), st, key, neverExpires, "attempt")
			require.NoError(t, err)
			require.True(t, claimed)
		}},
		{name: "earlier release's claim", prepare: func(t *testing.T, st *tempo.MemoryStore, _ *mockRPC, hash string) {
			require.NoError(t, st.Put(context.Background(), tempo.ChargeStoreKey(hash), hash))
		}},
		{name: "other challenge", prepare: func(t *testing.T, st *tempo.MemoryStore, _ *mockRPC, hash string) {
			require.NoError(t, st.Put(context.Background(), broadcastStoreKey(hash), "other-challenge"))
		}},
		{name: "no record", prepare: func(t *testing.T, st *tempo.MemoryStore, _ *mockRPC, hash string) {
			require.NoError(t, st.Delete(context.Background(), broadcastStoreKey(hash)))
		}},
		{name: "pending", prepare: func(_ *testing.T, _ *tempo.MemoryStore, rpc *mockRPC, _ string) {
			rpc.onGetReceipt = func(string) (*temporpc.JSONRPCResponse, error) {
				return &temporpc.JSONRPCResponse{}, nil
			}
		}},
		{name: "reverted", prepare: func(_ *testing.T, _ *tempo.MemoryStore, rpc *mockRPC, hash string) {
			rpc.receipts[hash]["status"] = "0x0"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, false, nil)
			rpc := newMockRPC(request)
			failReceiptFetch := true
			rpc.onGetReceipt = func(hash string) (*temporpc.JSONRPCResponse, error) {
				if failReceiptFetch && len(rpc.sentRawTxs) > 0 {
					failReceiptFetch = false
					return nil, fmt.Errorf("temporary receipt rpc failure")
				}
				return &temporpc.JSONRPCResponse{Result: rpc.receipts[hash]}, nil
			}
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			st := tempo.NewMemoryStore()
			intent, err := NewIntent(IntentConfig{Store: st, RPC: rpc})
			require.NoError(t, err)
			_, err = intent.Verify(ctx, credential, request.Map())
			require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
			require.Len(t, rpc.sentRawTxs, 1)

			// The payer presents the hash of the included transaction instead.
			hash := mustTxHash(rpc.sentRawTxs[0])
			rpc.receipts[hash]["transactionHash"] = hash
			pushed := *credential
			pushed.Payload = map[string]any{"type": "hash", "hash": hash}
			_, err = intent.Verify(ctx, &pushed, request.Map())
			require.NoError(t, err)
			if tc.prepare != nil {
				tc.prepare(t, st, rpc, hash)
			}

			rpc.onCall = drainedBalanceCall
			_, err = intent.Verify(ctx, credential, request.Map())
			require.ErrorContains(t, err, "transaction hash already used")
			want := mpp.ErrorTypeInvalidChallenge
			if tc.failed {
				want = mpp.ErrorTypeVerificationFailed
			}
			require.ErrorIs(t, err, want)
			assert.Len(t, rpc.sentRawTxs, 1)
			_, exists, err := st.Get(ctx, tempo.ChargeStoreKey(hash))
			require.NoError(t, err)
			assert.True(t, exists, "the hash stays claimed")
		})
	}
}

// Every retry of a sponsored broadcast that a hash payment counted fails
// verification, not only the first: a refused settlement releases the
// sponsored claim, as mppx does.
func TestChargeFlow_SponsoredBroadcastCountedByHashPayment(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, true, nil)
	rpc := newMockRPC(request)
	failReceiptFetch := true
	rpc.onGetReceipt = func(hash string) (*temporpc.JSONRPCResponse, error) {
		if failReceiptFetch && len(rpc.sentRawTxs) > 0 {
			failReceiptFetch = false
			return nil, fmt.Errorf("temporary receipt rpc failure")
		}
		return &temporpc.JSONRPCResponse{Result: rpc.receipts[hash]}, nil
	}
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	st := tempo.NewMemoryStore()
	intent, err := NewIntent(IntentConfig{Store: st, RPC: rpc, FeePayerPrivateKey: feePayerKey})
	require.NoError(t, err)
	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
	require.Len(t, rpc.sentRawTxs, 1)

	// A hash payment claims the included transfer without an owner.
	hash := mustTxHash(rpc.sentRawTxs[0])
	rpc.receipts[hash]["transactionHash"] = hash
	claimed, err := store.TryClaim(ctx, st, tempo.ChargeStoreKey(hash), neverExpires)
	require.NoError(t, err)
	require.True(t, claimed)

	rpc.onCall = drainedBalanceCall
	for range 3 {
		_, err = intent.Verify(ctx, credential, request.Map())
		require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
		require.ErrorContains(t, err, "transaction hash already used")
	}
	assert.Len(t, rpc.sentRawTxs, 1)
	_, exists, err := st.Get(ctx, tempo.ChargeStoreKey(hash))
	require.NoError(t, err)
	assert.True(t, exists, "the hash stays claimed")
}

// A transaction this server broadcast for one challenge never settles a
// credential for another challenge once it is on chain.
func TestChargeFlow_IncludedBroadcastRejectedForAnotherChallenge(t *testing.T) {
	ctx := context.Background()
	// The configured memo replaces the attribution memo, so the transaction
	// names no challenge and reaches the on-chain check for another one.
	request := buildRequest(t, false, nil)
	request.MethodDetails.Memo = "0x" + strings.Repeat("ab", 32)
	rpc := newMockRPC(request)
	failReceiptFetch := true
	rpc.onGetReceipt = func(hash string) (*temporpc.JSONRPCResponse, error) {
		if failReceiptFetch && len(rpc.sentRawTxs) > 0 {
			failReceiptFetch = false
			return nil, fmt.Errorf("temporary receipt rpc failure")
		}
		return &temporpc.JSONRPCResponse{Result: rpc.receipts[hash]}, nil
	}
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	require.NoError(t, err)
	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
	require.Len(t, rpc.sentRawTxs, 1)

	rpc.onCall = drainedBalanceCall
	other := *credential
	other.Challenge.ID = "other-challenge"
	_, err = intent.Verify(ctx, &other, request.Map())
	require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
	require.ErrorContains(t, err, "transaction is already on chain")
	assert.Len(t, rpc.sentRawTxs, 1)
}

// drainedBalanceCall fails every simulation, like a node after the payment
// spent the payer's balance and nonce.
func drainedBalanceCall(...interface{}) (*temporpc.JSONRPCResponse, error) {
	return temporpc.NewJSONRPCErrorResponse(1, temporpc.InvalidTransactionType, "execution reverted: insufficient balance", nil), nil
}

func TestChargeFlow_TransactionCredentialRetryRebroadcastsWhenNotIncluded(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	defaultSend := rpc.onSend
	dropped := true
	rpc.onSend = func(raw string) (string, map[string]any, error) {
		hash, receipt, err := defaultSend(raw)
		if dropped {
			// The node accepted the transaction but never included it.
			dropped = false
			return hash, nil, err
		}
		return hash, receipt, err
	}
	failReceiptFetch := true
	rpc.onGetReceipt = func(hash string) (*temporpc.JSONRPCResponse, error) {
		// Fail every receipt read after the first broadcast.
		if failReceiptFetch && len(rpc.sentRawTxs) > 0 {
			return nil, fmt.Errorf("temporary receipt rpc failure")
		}
		return &temporpc.JSONRPCResponse{Result: rpc.receipts[hash]}, nil
	}
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	require.NoError(t, err)

	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorContains(t, err, "outcome is unknown")
	require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
	failReceiptFetch = false

	// No receipt yet: the retry simulates and re-broadcasts the identical
	// signed transaction.
	receipt, err := intent.Verify(ctx, credential, request.Map())
	require.NoError(t, err)
	require.Len(t, rpc.sentRawTxs, 2)
	assert.Equal(t, rpc.sentRawTxs[0], rpc.sentRawTxs[1])
	assert.Equal(t, mustTxHash(rpc.sentRawTxs[1]), receipt.Reference)
}

func TestChargeFlow_TransactionCredentialReceiptWaitOutlivesRequest(t *testing.T) {
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	receiptLookups := 0
	rpc.onGetReceipt = func(hash string) (*temporpc.JSONRPCResponse, error) {
		if len(rpc.sentRawTxs) == 0 {
			// The checks before the broadcast find nothing on chain.
			return &temporpc.JSONRPCResponse{}, nil
		}
		receiptLookups++
		if receiptLookups == 1 {
			// The client disconnects while the receipt is pending.
			cancel()
			return &temporpc.JSONRPCResponse{}, nil
		}
		return &temporpc.JSONRPCResponse{Result: rpc.receipts[hash]}, nil
	}
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(context.Background(), buildChallenge(t, request))
	require.NoError(t, err)
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	require.NoError(t, err)

	receipt, err := intent.Verify(ctx, credential, request.Map())
	require.NoError(t, err)
	require.Len(t, rpc.sentRawTxs, 1)
	assert.Equal(t, mustTxHash(rpc.sentRawTxs[0]), receipt.Reference)
	assert.Equal(t, 2, receiptLookups)
}

func TestChargeFlow_TransactionRejectsMismatchedBroadcastHash(t *testing.T) {
	for _, feePayer := range []bool{false, true} {
		t.Run(fmt.Sprintf("feePayer=%t", feePayer), func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, feePayer, nil)
			rpc := newMockRPC(request)
			defaultSend := rpc.onSend
			rpc.onSend = func(raw string) (string, map[string]any, error) {
				_, receipt, err := defaultSend(raw)
				return testReceiptHash, receipt, err
			}
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			config := IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc}
			if feePayer {
				config.FeePayerPrivateKey = feePayerKey
			}
			intent, err := NewIntent(config)
			require.NoError(t, err)

			_, err = intent.Verify(ctx, credential, request.Map())
			require.ErrorContains(t, err, "broadcast transaction hash does not match the signed transaction")
			require.Len(t, rpc.sentRawTxs, 1)

			// The claim is released, so a retry against an honest node settles.
			rpc.onSend = defaultSend
			_, err = intent.Verify(ctx, credential, request.Map())
			require.NoError(t, err)
			assert.Len(t, rpc.sentRawTxs, 2)
		})
	}
}

func TestChargeFlow_TransactionCredentialReleasesReservationAfterBroadcastFailure(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	rpc.onSend = func(raw string) (string, map[string]any, error) {
		return "", nil, fmt.Errorf("network down")
	}
	clientMethod := newClientMethod(t, rpc, tempo.CredentialTypeTransaction)
	challenge := buildChallenge(t, request)

	credential, err := clientMethod.CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}
	{

		_, err := intent.Verify(ctx, credential, request.Map())
		if !assert.Falsef(t, err == nil || !strings.Contains(err.Error(), "Payment outcome is unknown"),
			"first Verify() error = %v, want submission failure", err) {
			return
		}
	}
	if !assert.Lenf(t, rpc.sentRawTxs, 1,
		"expected first Verify() to broadcast once, got %d", len(rpc.sentRawTxs)) {
		return
	}

	rpc.onSend = func(raw string) (string, map[string]any, error) {
		tx, err := deserializeTestTx(raw)
		if err != nil {
			return "", nil, err
		}
		sender, err := tempotx.VerifySignature(tx)
		if err != nil {
			return "", nil, err
		}
		return mustTxHash(raw), buildReceipt(raw, request, sender), nil
	}
	{
		_, err := intent.Verify(ctx, credential, request.Map())
		if !assert.NoErrorf(t, err,
			"second Verify() error = %v", err) {
			return
		}
	}
	if !assert.Lenf(t, rpc.sentRawTxs, 2,
		"expected second Verify() to broadcast after release, got %d broadcasts", len(rpc.sentRawTxs)) {
		return
	}

}

func TestChargeFlow_TransactionReplayAfterStateChangeIsTerminal(t *testing.T) {
	for _, tt := range []struct {
		name     string
		feePayer bool
		reason   string
	}{
		{name: "unsponsored", reason: "transaction hash already used"},
		{name: "sponsored", feePayer: true, reason: "sponsored transaction already used"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, tt.feePayer, []tempo.ChargeMode{tempo.ChargeModePull})
			rpc := newMockRPC(request)
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			config := IntentConfig{RPC: rpc, Store: tempo.NewMemoryStore()}
			if tt.feePayer {
				config.FeePayerPrivateKey = feePayerKey
			}
			intent, err := NewIntent(config)
			require.NoError(t, err)
			_, err = intent.Verify(ctx, credential, request.Map())
			require.NoError(t, err)

			// The first payment spent the payer's balance, so a replayed
			// simulation would now revert.
			rpc.callRequests = nil
			rpc.onCall = func(...interface{}) (*temporpc.JSONRPCResponse, error) {
				return temporpc.NewJSONRPCErrorResponse(1, temporpc.InvalidTransactionType, "execution reverted", nil), nil
			}
			_, err = intent.Verify(ctx, credential, request.Map())
			var replayed *mpp.PaymentError
			require.ErrorAs(t, err, &replayed)
			assert.Equal(t, http.StatusPaymentRequired, replayed.Status)
			assert.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
			assert.Equal(t, tt.reason, replayed.Detail)
			assert.Empty(t, rpc.callRequests)
			assert.Len(t, rpc.sentRawTxs, 1)
		})
	}
}

func TestFetchReceipt_RespectsContextCancellation(t *testing.T) {
	rpc := &mockRPC{receipts: map[string]map[string]any{}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	started := time.Now()
	_, err := fetchReceipt(ctx, rpc, testReceiptHash)
	if !assert.Falsef(t, err == nil || !strings.Contains(err.Error(), context.Canceled.Error()),
		"fetchReceipt() error = %v, want context cancellation", err) {
		return
	}

	if elapsed := time.Since(started); elapsed >= receiptRetryDelay/2 {
		assert.Failf(t, "", "fetchReceipt() took %s, want early cancellation before retry delay %s", elapsed, receiptRetryDelay)
		return
	}
}

func TestChargeFlow_TransactionCredentialRecoversConfirmedChargeAfterSubmissionError(t *testing.T) {
	for _, feePayer := range []bool{false, true} {
		t.Run(fmt.Sprintf("feePayer=%t", feePayer), func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, feePayer, nil)
			rpc := newMockRPC(request)
			var broadcastHash string
			rpc.onSend = func(raw string) (string, map[string]any, error) {
				tx, err := deserializeTestTx(raw)
				if err != nil {
					return "", nil, err
				}
				sender, err := tempotx.VerifySignature(tx)
				if err != nil {
					return "", nil, err
				}
				hash, err := tempotx.ComputeHash(raw)
				if err != nil {
					return "", nil, err
				}
				// The node included the transaction, but its RPC reply failed.
				broadcastHash = hash.Hex()
				rpc.receipts[broadcastHash] = buildReceipt(raw, request, sender)
				return "", nil, fmt.Errorf("connection reset")
			}
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc, FeePayerPrivateKey: feePayerKey})
			require.NoError(t, err)

			receipt, err := intent.Verify(ctx, credential, request.Map())
			require.NoError(t, err)
			assert.Equal(t, broadcastHash, receipt.Reference)
			require.Len(t, rpc.sentRawTxs, 1)

			_, err = intent.Verify(ctx, credential, request.Map())
			require.Error(t, err)
			assert.Len(t, rpc.sentRawTxs, 1, "replay must not rebroadcast")
		})
	}
}

func TestChargeFlow_TransactionCredentialKeepsRevertedChargeAfterSubmissionError(t *testing.T) {
	for _, feePayer := range []bool{false, true} {
		t.Run(fmt.Sprintf("feePayer=%t", feePayer), func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, feePayer, nil)
			rpc := newMockRPC(request)
			rpc.onSend = func(raw string) (string, map[string]any, error) {
				hash, err := tempotx.ComputeHash(raw)
				if err != nil {
					return "", nil, err
				}
				rpc.receipts[hash.Hex()] = map[string]any{"status": "0x0", "logs": []any{}}
				return "", nil, fmt.Errorf("connection reset")
			}
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			config := IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc}
			if feePayer {
				config.FeePayerPrivateKey = feePayerKey
			}
			intent, err := NewIntent(config)
			require.NoError(t, err)

			// The node included the transaction, which reverted: it can never
			// pay the challenge, so its claim stays.
			_, err = intent.Verify(ctx, credential, request.Map())
			require.ErrorContains(t, err, "transaction reverted")
			require.Len(t, rpc.sentRawTxs, 1)

			_, err = intent.Verify(ctx, credential, request.Map())
			require.ErrorContains(t, err, "already used")
			assert.Len(t, rpc.sentRawTxs, 1)
		})
	}
}

func TestChargeFlow_TransactionCredentialRecoversPendingChargeAfterSubmissionError(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	var mined map[string]any
	rpc.onSend = func(raw string) (string, map[string]any, error) {
		tx, err := deserializeTestTx(raw)
		if err != nil {
			return "", nil, err
		}
		sender, err := tempotx.VerifySignature(tx)
		if err != nil {
			return "", nil, err
		}
		mined = buildReceipt(raw, request, sender)
		// The send timed out with the caller's context while the transaction
		// was still pending in the mempool.
		cancel()
		return "", nil, context.Canceled
	}
	lookups := 0
	rpc.onGetReceipt = func(string) (*temporpc.JSONRPCResponse, error) {
		if len(rpc.sentRawTxs) == 0 {
			// The checks before the broadcast find nothing on chain.
			return &temporpc.JSONRPCResponse{}, nil
		}
		lookups++
		if lookups < 2 {
			return &temporpc.JSONRPCResponse{}, nil
		}
		return &temporpc.JSONRPCResponse{Result: mined}, nil
	}
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	require.NoError(t, err)

	_, err = intent.Verify(ctx, credential, request.Map())
	require.NoError(t, err)
	assert.Equal(t, 2, lookups)
}

func TestChargeFlow_TransactionCredentialChecksOnceAfterRejectedSubmission(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	rpc.onSend = func(string) (string, map[string]any, error) {
		return "", nil, fmt.Errorf("eth_sendRawTransaction: %w", &temporpc.JSONRPCError{Code: -32000, Message: "nonce too low"})
	}
	lookups := 0
	rpc.onGetReceipt = func(string) (*temporpc.JSONRPCResponse, error) {
		if len(rpc.sentRawTxs) > 0 {
			lookups++
		}
		return &temporpc.JSONRPCResponse{}, nil
	}
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	require.NoError(t, err)

	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorContains(t, err, "transaction submission failed")
	assert.Equal(t, 1, lookups)
}

func TestChargeFlow_TransactionCredentialWaitsAfterDuplicateSubmission(t *testing.T) {
	t.Parallel()
	const expiringNonceReplay = "nonce manager error: Tempo Transaction nonce error: ExpiringNonceReplay(ExpiringNonceReplay)"
	for _, tc := range []struct {
		name     string
		message  string
		feePayer bool
		mined    bool
	}{
		{name: "already known mined", message: "already known", mined: true},
		{name: "already known pending", message: "already known"},
		// Tempo rejects a retried send of an expiring-nonce transaction it
		// already accepted.
		{name: "expiring nonce replay mined", message: expiringNonceReplay, mined: true},
		{name: "expiring nonce replay pending", message: expiringNonceReplay},
		{name: "sponsored expiring nonce replay mined", message: expiringNonceReplay, feePayer: true, mined: true},
	} {
		mined := tc.mined
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			request := buildRequest(t, tc.feePayer, nil)
			rpc := newMockRPC(request)
			var receipt map[string]any
			// The node still holds the transaction an earlier attempt
			// broadcast and rejects the re-broadcast as a duplicate.
			rpc.onSend = func(raw string) (string, map[string]any, error) {
				tx, err := deserializeTestTx(raw)
				if err != nil {
					return "", nil, err
				}
				sender, err := tempotx.VerifySignature(tx)
				if err != nil {
					return "", nil, err
				}
				receipt = buildReceipt(raw, request, sender)
				return "", nil, fmt.Errorf("eth_sendRawTransaction: %w", &temporpc.JSONRPCError{Code: -32000, Message: tc.message})
			}
			lookups := 0
			rpc.onGetReceipt = func(string) (*temporpc.JSONRPCResponse, error) {
				if len(rpc.sentRawTxs) == 0 {
					return &temporpc.JSONRPCResponse{}, nil
				}
				lookups++
				if mined && lookups >= 3 {
					return &temporpc.JSONRPCResponse{Result: receipt}, nil
				}
				return &temporpc.JSONRPCResponse{}, nil
			}
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			config := IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc}
			if tc.feePayer {
				config.FeePayerPrivateKey = feePayerKey
			}
			intent, err := NewIntent(config)
			require.NoError(t, err)

			got, err := intent.Verify(ctx, credential, request.Map())
			if mined {
				// The pending transaction lands while the verifier polls.
				require.NoError(t, err)
				assert.Equal(t, mustTxHash(rpc.sentRawTxs[0]), got.Reference)
				assert.Equal(t, 3, lookups)
				return
			}
			require.ErrorContains(t, err, "outcome is unknown")
			require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
			assert.NotContains(t, err.Error(), "transaction submission failed")
			assert.Greater(t, lookups, 1)
		})
	}
}

// ctxStore fails store calls whose context has ended, like a network store.
type ctxStore struct{ *tempo.MemoryStore }

func (s ctxStore) TryClaim(ctx context.Context, key string, expires time.Time, owner ...string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return s.MemoryStore.TryClaim(ctx, key, expires, owner...)
}

func (s ctxStore) ReleaseClaim(ctx context.Context, key, owner string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.MemoryStore.ReleaseClaim(ctx, key, owner)
}

func (s ctxStore) Update(ctx context.Context, key string, fn store.UpdateFunc) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.MemoryStore.Update(ctx, key, fn)
}

func (s ctxStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.MemoryStore.Delete(ctx, key)
}

func TestChargeFlow_StoreWritesAfterSubmissionErrorOutliveRequestContext(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovered=%t", recovered), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// Fee-payer charges record the hash after recovery; others release
			// their reservation when nothing is recovered.
			feePayer := recovered
			request := buildRequest(t, feePayer, nil)
			rpc := newMockRPC(request)
			var broadcastHash string
			rpc.onSend = func(raw string) (string, map[string]any, error) {
				hash, err := tempotx.ComputeHash(raw)
				if err != nil {
					return "", nil, err
				}
				broadcastHash = hash.Hex()
				if recovered {
					tx, err := deserializeTestTx(raw)
					if err != nil {
						return "", nil, err
					}
					sender, err := tempotx.VerifySignature(tx)
					if err != nil {
						return "", nil, err
					}
					rpc.receipts[broadcastHash] = buildReceipt(raw, request, sender)
				}
				// The request ends while the RPC reply is lost.
				cancel()
				return "", nil, fmt.Errorf("connection reset")
			}
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(context.Background(), buildChallenge(t, request))
			require.NoError(t, err)
			store := ctxStore{tempo.NewMemoryStore()}
			intent, err := NewIntent(IntentConfig{Store: store, RPC: rpc, FeePayerPrivateKey: feePayerKey})
			require.NoError(t, err)

			receipt, err := intent.Verify(ctx, credential, request.Map())
			_, stored, getErr := store.Get(context.Background(), tempo.ChargeStoreKey(broadcastHash))
			require.NoError(t, getErr)
			if recovered {
				require.NoError(t, err)
				assert.Equal(t, broadcastHash, receipt.Reference)
				assert.True(t, stored, "recovered fee-payer charge must be recorded")
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "Payment outcome is unknown")
				assert.False(t, stored, "failed charge must release its reservation")
			}
		})
	}
}

func TestChargeFlow_TransactionCredentialBroadcastsCanonicalRecoveryID(t *testing.T) {
	for _, electrumFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("electrumFirst=%v", electrumFirst), func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, false, nil)
			rpc := newMockRPC(request)
			rpc.onSend = func(raw string) (string, map[string]any, error) {
				tx, err := deserializeTestTx(raw)
				if err != nil {
					return "", nil, err
				}
				sender, err := tempotx.VerifySignature(tx)
				if err != nil {
					return "", nil, err
				}
				hash, err := tempotx.ComputeHash(raw)
				if err != nil {
					return "", nil, err
				}
				return hash.Hex(), buildReceipt(raw, request, sender), nil
			}
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)

			rawForm := credential.Payload["signature"].(string)
			recoveryID := rawForm[len(rawForm)-2:]
			require.Contains(t, []string{"00", "01", "1b", "1c"}, recoveryID)
			parity := map[string]int{"00": 0, "01": 1, "1b": 0, "1c": 1}[recoveryID]
			body := rawForm[:len(rawForm)-2]
			rawForm = body + []string{"00", "01"}[parity]
			canonical := body + []string{"1b", "1c"}[parity]
			forms := []string{rawForm, canonical}
			if electrumFirst {
				forms[0], forms[1] = forms[1], forms[0]
			}

			intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
			require.NoError(t, err)

			credential.Payload["signature"] = forms[0]
			receipt, err := intent.Verify(ctx, credential, request.Map())
			require.NoError(t, err)
			require.Equal(t, []string{canonical}, rpc.sentRawTxs)
			require.Equal(t, crypto.Keccak256Hash(common.FromHex(canonical)).Hex(), receipt.Reference)

			credential.Payload["signature"] = forms[1]
			_, err = intent.Verify(ctx, credential, request.Map())
			require.ErrorContains(t, err, "transaction hash already used")
			require.Len(t, rpc.sentRawTxs, 1)
		})
	}
}

func TestChargeFlow_KeychainTransactionCredentialBroadcastsCanonicalRecoveryID(t *testing.T) {
	for _, legacyFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacyFirst=%v", legacyFirst), func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, false, nil)
			rpc := newMockRPC(request)
			rootSigner, err := temposigner.NewSigner(testPrivateKey)
			require.NoError(t, err)
			rpc.onSend = func(raw string) (string, map[string]any, error) {
				hash, err := tempotx.ComputeHash(raw)
				if err != nil {
					return "", nil, err
				}
				return hash.Hex(), buildReceipt(raw, request, rootSigner.Address()), nil
			}

			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			tx, err := deserializeTestTx(credential.Payload["signature"].(string))
			require.NoError(t, err)
			accessSigner, err := temposigner.NewSigner(accessKey)
			require.NoError(t, err)
			tx.Signature = nil
			tx.From = common.Address{}
			authorization := keychain.NewKeyAuthorization(42431, keychain.SignatureTypeSecp256k1, accessSigner.Address()).
				WithExpiry(uint64(time.Now().Add(5 * time.Minute).Unix()))
			require.NoError(t, authorization.SignAndAttach(tx, rootSigner))
			require.NoError(t, keychain.SignWithAccessKey(tx, accessSigner, rootSigner.Address()))
			rawForm, err := tempotx.Serialize(tx, nil)
			require.NoError(t, err)

			recoveryID := rawForm[len(rawForm)-2:]
			require.Contains(t, []string{"00", "01", "1b", "1c"}, recoveryID)
			parity := map[string]int{"00": 0, "01": 1, "1b": 0, "1c": 1}[recoveryID]
			body := rawForm[:len(rawForm)-2]
			rawForm = body + []string{"00", "01"}[parity]
			canonical := body + []string{"1b", "1c"}[parity]
			forms := []string{rawForm, canonical}
			if legacyFirst {
				forms[0], forms[1] = forms[1], forms[0]
			}

			intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
			require.NoError(t, err)

			credential.Payload["signature"] = forms[0]
			receipt, err := intent.Verify(ctx, credential, request.Map())
			require.NoError(t, err)
			require.Equal(t, []string{canonical}, rpc.sentRawTxs)
			require.Equal(t, crypto.Keccak256Hash(common.FromHex(canonical)).Hex(), receipt.Reference)

			credential.Payload["signature"] = forms[1]
			_, err = intent.Verify(ctx, credential, request.Map())
			require.ErrorContains(t, err, "transaction hash already used")
			require.Len(t, rpc.sentRawTxs, 1)
		})
	}
}

// A pull credential whose signed transaction is already on chain is rejected
// even when this server holds no replay record for it: another server, or an
// earlier settlement whose record expired, may already have counted it.
func TestChargeFlow_TransactionAlreadyIncludedRejected(t *testing.T) {
	for _, feePayer := range []bool{false, true} {
		t.Run(fmt.Sprintf("feePayer=%t", feePayer), func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, feePayer, nil)
			config := func(rpc *mockRPC) IntentConfig {
				config := IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc}
				if feePayer {
					config.FeePayerPrivateKey = feePayerKey
				}
				return config
			}

			// Another server settles the credential.
			rpc := newMockRPC(request)
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			other, err := NewIntent(config(rpc))
			require.NoError(t, err)
			receipt, err := other.Verify(ctx, credential, request.Map())
			require.NoError(t, err)
			require.Len(t, rpc.sentRawTxs, 1)
			assert.Equal(t, mustTxHash(rpc.sentRawTxs[0]), receipt.Reference)

			// This server shares the chain but not the replay records.
			rpc.onCall = drainedBalanceCall
			intent, err := NewIntent(config(rpc))
			require.NoError(t, err)
			_, err = intent.Verify(ctx, credential, request.Map())
			require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
			require.ErrorContains(t, err, "transaction is already on chain")
			assert.Len(t, rpc.sentRawTxs, 1)
		})
	}
}

func TestChargeFlow_ConcurrentTransactionReplay(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	credential, err := newClientMethod(t, newMockRPC(request), tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	store := tempo.NewMemoryStore()
	start := make(chan struct{})
	results := make(chan error, 8)
	for range 8 {
		rpc := newMockRPC(request)
		intent, err := NewIntent(IntentConfig{RPC: rpc, Store: store})
		require.NoError(t, err)
		go func() {
			<-start
			_, err := intent.Verify(ctx, credential, request.Map())
			results <- err
		}()
	}
	close(start)
	successes := 0
	for range 8 {
		if err := <-results; err == nil {
			successes++
		} else {
			assert.ErrorContains(t, err, "transaction hash already used")
		}
	}
	assert.Equal(t, 1, successes)
}

func TestBroadcastOutcomeUnknownDoesNotExposeTransportDetails(t *testing.T) {
	err := broadcastOutcomeUnknown("challenge")
	var paymentErr *mpp.PaymentError
	if !errors.As(err, &paymentErr) {
		t.Fatalf("expected payment error, got %T", err)
	}
	if strings.Contains(paymentErr.Detail, "api-secret") || strings.Contains(paymentErr.Detail, "rpc.example") {
		t.Fatalf("transport detail leaked: %s", paymentErr.Detail)
	}
}

// A first broadcast of an unsponsored transaction without this challenge's
// attribution memo, on a route with a methodDetails.memo, that the node
// already holds was submitted by someone else, such as a payer's own pending
// transaction copied from the mempool: it is not settled and leaves no
// broadcast record, so it is refused as replayed, never answered with an
// unknown outcome, and once it lands a retry is refused as already on chain.
func TestChargeFlow_UnboundDuplicateFirstBroadcastIsNotSettled(t *testing.T) {
	ctx := context.Background()
	request := withMemo(buildRequest(t, false, nil), serverMemo)
	rpc := newMockRPC(request)
	var receipt map[string]any
	rpc.onSend = func(raw string) (string, map[string]any, error) {
		tx, err := deserializeTestTx(raw)
		if err != nil {
			return "", nil, err
		}
		sender, err := tempotx.VerifySignature(tx)
		if err != nil {
			return "", nil, err
		}
		receipt = buildReceipt(raw, request, sender)
		return "", nil, fmt.Errorf("eth_sendRawTransaction: %w", &temporpc.JSONRPCError{Code: -32000, Message: "already known"})
	}
	rpc.onGetReceipt = func(string) (*temporpc.JSONRPCResponse, error) {
		if receipt == nil {
			return &temporpc.JSONRPCResponse{}, nil
		}
		return &temporpc.JSONRPCResponse{Result: receipt}, nil
	}
	// The client pays the server memo on the primary transfer, which binds
	// nothing to this challenge.
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	store := tempo.NewMemoryStore()
	intent, err := NewIntent(IntentConfig{Store: store, RPC: rpc})
	require.NoError(t, err)

	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	require.NotErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
	require.ErrorContains(t, err, "submitted elsewhere")
	_, exists, err := store.Get(ctx, broadcastStoreKey(mustTxHash(rpc.sentRawTxs[0])))
	require.NoError(t, err)
	assert.False(t, exists, "a duplicate of someone else's submission leaves no broadcast record")
	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
	require.ErrorContains(t, err, "already on chain")
	assert.Len(t, rpc.sentRawTxs, 1)
}

// A JSON-RPC internal error or timeout from the send says nothing about
// whether the node admitted the transaction, so its outcome is unknown and
// the broadcast record stays for a retry.
func TestChargeFlow_AmbiguousSendErrorIsOutcomeUnknown(t *testing.T) {
	for name, rpcErr := range map[string]*temporpc.JSONRPCError{
		"internal error": {Code: -32603, Message: "internal error"},
		"timeout":        {Code: -32000, Message: "request timed out"},
		"eip-7966":       {Code: 4, Message: "transaction not included"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, false, nil)
			rpc := newMockRPC(request)
			rpc.onSend = func(string) (string, map[string]any, error) {
				return "", nil, fmt.Errorf("eth_sendRawTransaction: %w", rpcErr)
			}
			rpc.onGetReceipt = func(string) (*temporpc.JSONRPCResponse, error) {
				return &temporpc.JSONRPCResponse{}, nil
			}
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			store := tempo.NewMemoryStore()
			intent, err := NewIntent(IntentConfig{Store: store, RPC: rpc})
			require.NoError(t, err)

			_, err = intent.Verify(ctx, credential, request.Map())
			require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
			_, exists, err := store.Get(ctx, broadcastStoreKey(mustTxHash(rpc.sentRawTxs[0])))
			require.NoError(t, err)
			assert.True(t, exists)
		})
	}
}

// settledElsewhere has another server, sharing the chain but not the replay
// records, settle credential, and returns the hash of the transaction it
// broadcast.
func settledElsewhere(t *testing.T, feePayer bool) (*mockRPC, tempo.ChargeRequest, *mpp.Credential, func() IntentConfig, string) {
	t.Helper()
	ctx := context.Background()
	request := buildRequest(t, feePayer, nil)
	rpc := newMockRPC(request)
	config := func() IntentConfig {
		config := IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc}
		if feePayer {
			config.FeePayerPrivateKey = feePayerKey
		}
		return config
	}
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	other, err := NewIntent(config())
	require.NoError(t, err)
	_, err = other.Verify(ctx, credential, request.Map())
	require.NoError(t, err)
	require.Len(t, rpc.sentRawTxs, 1)
	rpc.onCall = drainedBalanceCall
	return rpc, request, credential, config, mustTxHash(rpc.sentRawTxs[0])
}

// A transaction already on chain and reverted before this server broadcasts
// it can never settle, whoever broadcast it, so it fails verification with
// the reverted hash rather than as a replay, as in mppx, and nothing is sent.
func TestChargeFlow_TransactionRevertedBeforeBroadcastReportsRevertedTransaction(t *testing.T) {
	for _, feePayer := range []bool{false, true} {
		t.Run(fmt.Sprintf("feePayer=%t", feePayer), func(t *testing.T) {
			ctx := context.Background()
			rpc, request, credential, config, hash := settledElsewhere(t, feePayer)
			rpc.receipts[hash]["status"] = "0x0"
			intent, err := NewIntent(config())
			require.NoError(t, err)

			for range 2 {
				_, err = intent.Verify(ctx, credential, request.Map())
				require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
				require.NotErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
				var paymentErr *mpp.PaymentError
				require.ErrorAs(t, err, &paymentErr)
				assert.Equal(t, map[string]any{"revertedTransaction": hash}, paymentErr.Details)
			}
			assert.Len(t, rpc.sentRawTxs, 1)
		})
	}
}

// A receipt looked up before broadcast for another transaction hash fails
// verification, as in mppx, and nothing is sent.
func TestChargeFlow_IncludedReceiptForAnotherHashFailsVerification(t *testing.T) {
	for _, feePayer := range []bool{false, true} {
		t.Run(fmt.Sprintf("feePayer=%t", feePayer), func(t *testing.T) {
			ctx := context.Background()
			rpc, request, credential, config, hash := settledElsewhere(t, feePayer)
			rpc.receipts[hash]["transactionHash"] = "0x" + strings.Repeat("aa", 32)
			intent, err := NewIntent(config())
			require.NoError(t, err)

			_, err = intent.Verify(ctx, credential, request.Map())
			require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
			require.NotErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
			require.ErrorContains(t, err, "receipt transaction hash does not match the signed transaction")
			assert.Len(t, rpc.sentRawTxs, 1)
		})
	}
}

// A first broadcast of a sponsored or challenge-bound transaction that the
// node already holds may be this server's own send, resent by the transport:
// a sponsored transaction's final bytes come from this server, and a
// challenge-bound one pays this challenge whoever sent it. Its broadcast
// record stays when the outcome is unknown, so a retry settles it once it
// lands instead of being refused as replayed.
func TestChargeFlow_DuplicateFirstBroadcastKeepsRecordWhenSponsoredOrBound(t *testing.T) {
	t.Parallel()
	for _, feePayer := range []bool{false, true} {
		t.Run(fmt.Sprintf("feePayer=%t", feePayer), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			request := buildRequest(t, feePayer, nil)
			rpc := newMockRPC(request)
			var mu sync.Mutex
			var receipt map[string]any
			landed := false
			rpc.onSend = func(raw string) (string, map[string]any, error) {
				tx, err := deserializeTestTx(raw)
				if err != nil {
					return "", nil, err
				}
				sender, err := tempotx.VerifySignature(tx)
				if err != nil {
					return "", nil, err
				}
				mu.Lock()
				receipt = buildReceipt(raw, request, sender)
				mu.Unlock()
				return "", nil, fmt.Errorf("eth_sendRawTransaction: %w", &temporpc.JSONRPCError{Code: -32000, Message: "already known"})
			}
			rpc.onGetReceipt = func(string) (*temporpc.JSONRPCResponse, error) {
				mu.Lock()
				defer mu.Unlock()
				if !landed {
					return &temporpc.JSONRPCResponse{}, nil
				}
				return &temporpc.JSONRPCResponse{Result: receipt}, nil
			}
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			store := tempo.NewMemoryStore()
			config := IntentConfig{Store: store, RPC: rpc}
			if feePayer {
				config.FeePayerPrivateKey = feePayerKey
			}
			intent, err := NewIntent(config)
			require.NoError(t, err)

			_, err = intent.Verify(ctx, credential, request.Map())
			require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
			require.Len(t, rpc.sentRawTxs, 1)
			hash := mustTxHash(rpc.sentRawTxs[0])
			_, exists, err := store.Get(ctx, broadcastStoreKey(hash))
			require.NoError(t, err)
			assert.True(t, exists, "the broadcast record stays for a retry")

			mu.Lock()
			landed = true
			mu.Unlock()
			got, err := intent.Verify(ctx, credential, request.Map())
			require.NoError(t, err, "a retry settles the landed transaction")
			assert.Equal(t, hash, got.Reference)
			assert.Len(t, rpc.sentRawTxs, 1)
		})
	}
}
