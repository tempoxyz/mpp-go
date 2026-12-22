package chargeserver

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	"github.com/tempoxyz/tempo-go/pkg/keychain"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	chargeclient "github.com/tempoxyz/mpp-go/pkg/tempo/client"
)

func TestChargeHTTPFlow_KeychainFeePayerSigningForm(t *testing.T) {
	cases := []struct {
		name          string
		legacyYParity bool
	}{
		{name: "canonical y parity"},
		{name: "legacy y parity", legacyYParity: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, true, nil)
			rpc := newMockRPC(request)

			rootSigner, err := temposigner.NewSigner(testPrivateKey)
			if err != nil {
				t.Fatalf("NewSigner(root) error = %v", err)
			}
			feePayerSigner, err := temposigner.NewSigner(feePayerKey)
			if err != nil {
				t.Fatalf("NewSigner(fee payer) error = %v", err)
			}

			rpc.onSend = func(raw string) (string, map[string]any, error) {
				broadcast, err := deserializeTestTx(raw)
				if err != nil {
					return "", nil, err
				}
				if broadcast.Signature == nil || broadcast.Signature.Type != "keychain" {
					return "", nil, fmt.Errorf("broadcast signature = %#v, want keychain", broadcast.Signature)
				}
				if broadcast.KeyAuthorization == nil {
					return "", nil, fmt.Errorf("broadcast omitted key authorization")
				}
				// The local fee payer pays gas in its allowed fee token (pathUSD on
				// Moderato), not in the charge currency.
				if broadcast.FeeToken != common.HexToAddress(tempo.PathUSDAddress) {
					return "", nil, fmt.Errorf("broadcast fee token = %s, want %s", broadcast.FeeToken.Hex(), tempo.PathUSDAddress)
				}
				// Nodes hash keychain inner signatures with a 27/28 recovery ID,
				// so the broadcast uses that encoding for either input form.
				gotParity := raw[len(raw)-2:]
				if gotParity != "1b" && gotParity != "1c" {
					return "", nil, fmt.Errorf("broadcast y parity = 0x%s, want 27/28", gotParity)
				}
				feePayer, err := tempotx.VerifyFeePayerSignature(broadcast, rootSigner.Address())
				if err != nil {
					return "", nil, err
				}
				if feePayer != feePayerSigner.Address() {
					return "", nil, fmt.Errorf("broadcast fee payer = %s, want %s", feePayer.Hex(), feePayerSigner.Address().Hex())
				}
				return mustTxHash(raw), buildReceipt(raw, request, rootSigner.Address()), nil
			}

			intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc, FeePayerPrivateKey: feePayerKey})
			if err != nil {
				t.Fatalf("NewIntent() error = %v", err)
			}
			method := newMethod(methodConfig{
				Intent:     intent,
				Currencies: []string{testCurrency},
				Recipient:  testRecipient,
				ChainID:    42431,
				FeePayer:   true,
			})
			payment, err := server.New(method, testRealm, "test-secret-key-at-least-32-bytes")
			if err != nil {
				t.Fatalf("server.New() error = %v", err)
			}
			handler := server.ChargeMiddleware(payment, server.ChargeParams{
				Amount:   "0.50",
				FeePayer: true,
			})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			httpServer := httptest.NewServer(handler)
			defer httpServer.Close()

			challengeResponse, err := httpServer.Client().Get(httpServer.URL)
			if err != nil {
				t.Fatalf("GET challenge error = %v", err)
			}
			_ = challengeResponse.Body.Close()
			if challengeResponse.StatusCode != http.StatusPaymentRequired {
				t.Fatalf("challenge status = %d, want %d", challengeResponse.StatusCode, http.StatusPaymentRequired)
			}
			challenge, err := mpp.ParseChallenge(challengeResponse.Header.Get("WWW-Authenticate"))
			if err != nil {
				t.Fatalf("ParseChallenge() error = %v", err)
			}
			credential := buildKeychainFeePayerCredential(t, rpc, challenge, keychainCredentialOptions{
				legacyYParity: tc.legacyYParity,
			})

			paidRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL, nil)
			if err != nil {
				t.Fatalf("NewRequestWithContext() error = %v", err)
			}
			paidRequest.Header.Set("Authorization", mpptest.FormatCredential(credential))
			paidResponse, err := httpServer.Client().Do(paidRequest)
			if err != nil {
				t.Fatalf("paid GET error = %v", err)
			}
			_ = paidResponse.Body.Close()
			if paidResponse.StatusCode != http.StatusOK {
				t.Fatalf("paid status = %d, want %d", paidResponse.StatusCode, http.StatusOK)
			}
			if _, err := mpp.ParseReceipt(paidResponse.Header.Get("Payment-Receipt")); err != nil {
				t.Fatalf("ParseReceipt() error = %v", err)
			}
			if len(rpc.sentRawTxs) != 1 {
				t.Fatalf("broadcast count = %d, want 1", len(rpc.sentRawTxs))
			}
		})
	}
}

func TestChargeFlow_KeychainFeePayerSigningFormRejectsTampering(t *testing.T) {
	cases := []struct {
		name      string
		options   keychainCredentialOptions
		wantError string
	}{
		{
			name:      "sender does not match keychain root",
			options:   keychainCredentialOptions{sender: common.HexToAddress("0x1111111111111111111111111111111111111111")},
			wantError: "transaction signature is invalid",
		},
		{
			name:      "sender is zero address",
			options:   keychainCredentialOptions{zeroSender: true},
			wantError: "failed to deserialize transaction payload",
		},
		{
			name:      "fee token is not an allowed fee token",
			options:   keychainCredentialOptions{feeToken: common.HexToAddress("0x20c0000000000000000000000000000000000002")},
			wantError: "fee payer transaction fee token is not supported",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := buildRequest(t, true, nil)
			rpc := newMockRPC(request)
			challenge := buildChallenge(t, request)
			credential := buildKeychainFeePayerCredential(t, rpc, challenge, tc.options)
			intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc, FeePayerPrivateKey: feePayerKey})
			if err != nil {
				t.Fatalf("NewIntent() error = %v", err)
			}

			_, err = intent.Verify(context.Background(), credential, request.Map())
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("Verify() error = %v, want %q", err, tc.wantError)
			}
			if len(rpc.sentRawTxs) != 0 {
				t.Fatalf("broadcast count = %d, want 0", len(rpc.sentRawTxs))
			}
		})
	}
}

type keychainCredentialOptions struct {
	feeToken      common.Address
	legacyYParity bool
	sender        common.Address
	zeroSender    bool
}

func buildKeychainFeePayerCredential(
	t *testing.T,
	rpc tempo.RPCClient,
	challenge *mpp.Challenge,
	options keychainCredentialOptions,
) *mpp.Credential {
	t.Helper()

	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(context.Background(), challenge)
	if err != nil {
		t.Fatalf("CreateCredential() error = %v", err)
	}
	tx, err := deserializeTestTx(credential.Payload["signature"].(string))
	if err != nil {
		t.Fatalf("Deserialize(seed) error = %v", err)
	}

	rootSigner, err := temposigner.NewSigner(testPrivateKey)
	if err != nil {
		t.Fatalf("NewSigner(root) error = %v", err)
	}
	accessSigner, err := temposigner.NewSigner(accessKey)
	if err != nil {
		t.Fatalf("NewSigner(access) error = %v", err)
	}
	tx.Signature = nil
	tx.From = common.Address{}
	feeToken := options.feeToken
	if feeToken == (common.Address{}) {
		feeToken = common.HexToAddress(tempo.PathUSDAddress)
	}
	tx.FeeToken = feeToken
	authorization := keychain.NewKeyAuthorization(42431, keychain.SignatureTypeSecp256k1, accessSigner.Address()).
		WithExpiry(uint64(time.Now().Add(5 * time.Minute).Unix()))
	if err := authorization.SignAndAttach(tx, rootSigner); err != nil {
		t.Fatalf("SignAndAttach() error = %v", err)
	}
	if err := keychain.SignWithAccessKey(tx, accessSigner, rootSigner.Address()); err != nil {
		t.Fatalf("SignWithAccessKey() error = %v", err)
	}
	if options.legacyYParity {
		// Use the other recovery-byte form: 0/1 or 27/28.
		if v := &tx.Signature.Raw[keychain.KeychainSignatureLength-1]; *v < 27 {
			*v += 27
		} else {
			*v -= 27
		}
	}

	sender := options.sender
	if sender == (common.Address{}) && !options.zeroSender {
		sender = rootSigner.Address()
	}
	serialized, err := tempotx.Serialize(tx, &tempotx.SerializeOptions{
		Format: tempotx.FormatFeePayer,
		Sender: sender,
	})
	if err != nil {
		t.Fatalf("Serialize(FormatFeePayer) error = %v", err)
	}
	if !strings.HasPrefix(serialized, "0x78") {
		t.Fatalf("serialized transaction prefix = %.4s, want 0x78", serialized)
	}
	credential.Payload["signature"] = serialized
	return credential
}

func TestChargeFlow_FeePayerRetrySettlesOwnIncludedBroadcast(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, true, nil)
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
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc, FeePayerPrivateKey: feePayerKey})
	require.NoError(t, err)

	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorContains(t, err, "outcome is unknown")
	require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
	require.Len(t, rpc.sentRawTxs, 1)

	// The transaction was included in the meantime. This server recorded
	// broadcasting it for this challenge, so its receipt is found before
	// any simulation and the retry settles from it once, without
	// re-broadcasting.
	rpc.onCall = drainedBalanceCall
	receipt, err := intent.Verify(ctx, credential, request.Map())
	require.NoError(t, err)
	assert.Equal(t, mustTxHash(rpc.sentRawTxs[0]), receipt.Reference)
	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
	require.ErrorContains(t, err, "already used")
	assert.Len(t, rpc.sentRawTxs, 1)
}

// A sponsored retry that arrives after its fee payer deadline settles a
// transaction this server broadcast that landed, and is rejected when its
// transaction never landed. Validate, which never settles, reports the
// deadline.
func TestChargeFlow_FeePayerRetryAfterDeadline(t *testing.T) {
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
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc, FeePayerPrivateKey: feePayerKey})
	require.NoError(t, err)

	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorContains(t, err, "outcome is unknown")
	require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
	require.Len(t, rpc.sentRawTxs, 1)

	// Less than 15 seconds of the 60-second window are left.
	intent.now = func() time.Time { return time.Now().Add(50 * time.Second) }
	rpc.onCall = drainedBalanceCall
	_, err = intent.Validate(ctx, credential, request.Map())
	require.ErrorContains(t, err, "remaining validity")
	receipt, err := intent.Verify(ctx, credential, request.Map())
	require.NoError(t, err)
	require.Len(t, rpc.sentRawTxs, 1)
	assert.Equal(t, mustTxHash(rpc.sentRawTxs[0]), receipt.Reference)

	// The same late credential is rejected when its transaction never landed.
	unsentRPC := newMockRPC(request)
	unsent, err := newClientMethod(t, unsentRPC, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	late, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: unsentRPC, FeePayerPrivateKey: feePayerKey})
	require.NoError(t, err)
	late.now = intent.now
	_, err = late.Verify(ctx, unsent, request.Map())
	require.ErrorContains(t, err, "remaining validity")
	assert.Empty(t, unsentRPC.sentRawTxs)
}

// failNthPutIfAbsentStore fails its failOn-th PutIfAbsent call.
type failNthPutIfAbsentStore struct {
	tempo.Store
	failOn int
	calls  int
}

func (s *failNthPutIfAbsentStore) PutIfAbsent(ctx context.Context, key, value string) (bool, error) {
	s.calls++
	if s.calls == s.failOn {
		return false, errors.New("store unavailable")
	}
	return s.Store.PutIfAbsent(ctx, key, value)
}

// A sponsored payment whose final replay claim fails after the transaction is
// included keeps its broadcast record, so a retry settles the included
// transaction from its receipt without re-broadcasting.
func TestChargeFlow_FeePayerRetryAfterFinalClaimStoreFailure(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, true, nil)
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)

	// Call 1 claims the sponsored transaction, calls 2 and 3 record the
	// broadcast, call 4 claims the included transaction hash.
	store := &failNthPutIfAbsentStore{Store: tempo.NewMemoryStore(), failOn: 4}
	intent, err := NewIntent(IntentConfig{Store: store, RPC: rpc, FeePayerPrivateKey: feePayerKey})
	require.NoError(t, err)

	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorContains(t, err, "store unavailable")
	require.Len(t, rpc.sentRawTxs, 1)

	// The transaction is on chain and the payer's balance is spent.
	rpc.onCall = drainedBalanceCall
	receipt, err := intent.Verify(ctx, credential, request.Map())
	require.NoError(t, err)
	assert.Equal(t, mustTxHash(rpc.sentRawTxs[0]), receipt.Reference)
	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
	assert.Len(t, rpc.sentRawTxs, 1)
}

func TestChargeFlow_RejectsFeePayerTransactionOutsideSponsorPolicy(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, true, nil)
	rpc := newMockRPC(request)
	rpc.estimateGas = fmt.Sprintf("0x%x", feePayerMaxGas)
	clientMethod := newClientMethod(t, rpc, tempo.CredentialTypeTransaction)
	challenge := buildChallenge(t, request)

	credential, err := clientMethod.CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc, FeePayerPrivateKey: feePayerKey})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}

	if _, err := intent.Verify(ctx, credential, request.Map()); err == nil || !strings.Contains(err.Error(), "sponsor policy") {
		assert.Failf(t, "", "Verify() error = %v, want sponsor policy rejection", err)
		return
	}
}

func TestChargeFlow_FeePayerTransactionUsesEnvelopeOnceAfterRevert(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, true, nil)
	rpc := newMockRPC(request)
	rpc.onSend = func(raw string) (string, map[string]any, error) {
		return mustTxHash(raw), map[string]any{"status": "0x0", "logs": []any{}}, nil
	}
	clientMethod := newClientMethod(t, rpc, tempo.CredentialTypeTransaction)
	challenge := buildChallenge(t, request)

	credential, err := clientMethod.CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc, FeePayerPrivateKey: feePayerKey})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}
	{

		_, err := intent.Verify(ctx, credential, request.Map())
		if !assert.Falsef(t, err == nil || !strings.Contains(err.Error(), "transaction reverted"),
			"first Verify() error = %v, want reverted transaction", err) {
			return
		}
	}
	if !assert.Lenf(t, rpc.sentRawTxs, 1,
		"expected 1 broadcast after first Verify(), got %d", len(rpc.sentRawTxs)) {
		return
	}
	{

		_, err := intent.Verify(ctx, credential, request.Map())
		if !assert.Falsef(t, err == nil || !strings.Contains(err.Error(), "sponsored transaction already used"),
			"second Verify() error = %v, want reused envelope rejection", err) {
			return
		}
	}
	if !assert.Lenf(t, rpc.sentRawTxs, 1,
		"expected no second broadcast, got %d", len(rpc.sentRawTxs)) {
		return
	}

}

func TestChargeFlow_FeePayerDistinctPayersShareChallenge(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, true, nil)
	rpc := newMockRPC(request)
	// Give every broadcast its own hash so the post-receipt hash reservation
	// does not conflate the two payments.
	rpc.onSend = func(raw string) (string, map[string]any, error) {
		tx, err := deserializeTestTx(raw)
		if err != nil {
			return "", nil, err
		}
		sender, err := tempotx.VerifySignature(tx)
		if err != nil {
			return "", nil, err
		}
		hash := crypto.Keccak256Hash(common.FromHex(raw)).Hex()
		return hash, buildReceipt(raw, request, sender), nil
	}
	challenge := buildChallenge(t, request)

	firstPayer := newClientMethod(t, rpc, tempo.CredentialTypeTransaction)
	firstCredential, err := firstPayer.CreateCredential(ctx, challenge)
	require.NoError(t, err)

	secondPayer, err := chargeclient.New(chargeclient.Config{
		PaymentPolicy:  func(context.Context, tempo.ChargeRequest) error { return nil },
		PrivateKey:     secondPayerPrivateKey,
		RPC:            rpc,
		ChainID:        42431,
		CredentialType: tempo.CredentialTypeTransaction,
	})
	require.NoError(t, err)
	secondCredential, err := secondPayer.CreateCredential(ctx, challenge)
	require.NoError(t, err)
	require.NotEqual(t, firstCredential, secondCredential)

	store := newRecordingStore()
	intent, err := NewIntent(IntentConfig{RPC: rpc, Store: store, FeePayerPrivateKey: feePayerKey})
	require.NoError(t, err)

	// Two payers answering the same challenge each get sponsored.
	_, err = intent.Verify(ctx, firstCredential, request.Map())
	require.NoError(t, err)
	_, err = intent.Verify(ctx, secondCredential, request.Map())
	require.NoError(t, err)
	require.Len(t, rpc.sentRawTxs, 2)

	// Resubmitting an envelope is still rejected before any co-signing.
	_, err = intent.Verify(ctx, firstCredential, request.Map())
	require.ErrorContains(t, err, "sponsored transaction already used")
	require.Len(t, rpc.sentRawTxs, 2)
}

func TestChargeFlow_FeePayerCanonicalReplay(t *testing.T) {
	for _, firstFeePayerForm := range []bool{false, true} {
		t.Run(fmt.Sprint(firstFeePayerForm), func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, true, nil)
			rpc := newMockRPC(request)
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			normal := credential.Payload["signature"].(string)
			tx, err := deserializeTestTx(normal)
			require.NoError(t, err)
			sender, err := tempotx.VerifySignature(tx)
			require.NoError(t, err)
			alternate, err := tempotx.Serialize(tx, &tempotx.SerializeOptions{Format: tempotx.FormatFeePayer, Sender: sender})
			require.NoError(t, err)
			forms := []string{normal, alternate}
			if firstFeePayerForm {
				forms[0], forms[1] = forms[1], forms[0]
			}
			intent, err := NewIntent(IntentConfig{RPC: rpc, Store: tempo.NewMemoryStore(), FeePayerPrivateKey: feePayerKey})
			require.NoError(t, err)
			credential.Payload["signature"] = forms[0]
			_, err = intent.Verify(ctx, credential, request.Map())
			require.NoError(t, err)
			credential.Payload["signature"] = forms[1]
			_, err = intent.Verify(ctx, credential, request.Map())
			require.ErrorContains(t, err, "sponsored transaction already used")
			require.Len(t, rpc.sentRawTxs, 1)
		})
	}
}

func TestChargeFlow_FeePayerHonorsLegacyReservation(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, true, nil)
	rpc := newMockRPC(request)
	challenge := buildChallenge(t, request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, challenge)
	require.NoError(t, err)
	store := tempo.NewMemoryStore()
	require.NoError(t, store.Put(ctx, legacySponsoredChallengeStoreKey(challenge.ID), challenge.ID))
	intent, err := NewIntent(IntentConfig{RPC: rpc, Store: store, FeePayerPrivateKey: feePayerKey})
	require.NoError(t, err)
	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorContains(t, err, "fee payer challenge already used")
	require.Empty(t, rpc.sentRawTxs)
}

func TestChargeFlow_FeePayerTransactionFailsPreflightBeforeBroadcast(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, true, nil)
	rpc := newMockRPC(request)
	rpc.onCall = func(params ...interface{}) (*temporpc.JSONRPCResponse, error) {
		callObject, ok := params[0].(map[string]any)
		if !assert.Truef(t, ok,
			"eth_call params[0] type = %T, want map[string]any", params[0]) {
			return *new(*temporpc.JSONRPCResponse), *new(error)
		}

		if _, finalEnvelope := callObject["feePayer"]; !finalEnvelope {
			// The sender's simulation runs at the broadcast gas limit with
			// no fee token or fee per gas, so the sender is charged no fee.
			assert.NotEmpty(t, callObject["gas"])
			assert.NotContains(t, callObject, "feeToken")
			assert.NotContains(t, callObject, "maxFeePerGas")
			assert.NotContains(t, callObject, "maxPriorityFeePerGas")
			assert.NotContains(t, callObject, "feePayerSignature")
			return &temporpc.JSONRPCResponse{Result: rpc.callResult}, nil
		}
		if !assert.NotEqual(t, "", callObject["from"],
			"eth_call object missing from") {
			return *new(*temporpc.JSONRPCResponse), *new(error)
		}
		wantFeeToken := common.HexToAddress(tempo.PathUSDAddress).Hex()
		if !assert.Equalf(t, wantFeeToken, callObject["feeToken"],
			"eth_call feeToken = %v, want %s", callObject["feeToken"], wantFeeToken) {
			return *new(*temporpc.JSONRPCResponse), *new(error)
		}

		calls, ok := callObject["calls"].([]map[string]any)
		if !assert.Falsef(t, !ok || len(calls) == 0,
			"eth_call calls = %#v, want non-empty call batch", callObject["calls"]) {
			return *new(*temporpc.JSONRPCResponse), *new(error)
		}
		{

			_, ok := callObject["nonceKey"]
			if !assert.True(t, ok,
				"eth_call object missing nonceKey") {
				return *new(*temporpc.JSONRPCResponse), *new(error)
			}
		}
		{

			_, ok := callObject["validBefore"]
			if !assert.True(t, ok,
				"eth_call object missing validBefore") {
				return *new(*temporpc.JSONRPCResponse), *new(error)
			}
		}

		return temporpc.NewJSONRPCErrorResponse(1, temporpc.InvalidTransactionType, "execution reverted", nil), nil
	}
	clientMethod := newClientMethod(t, rpc, tempo.CredentialTypeTransaction)
	challenge := buildChallenge(t, request)

	credential, err := clientMethod.CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	store := newRecordingStore()
	intent, err := NewIntent(IntentConfig{RPC: rpc, Store: store, FeePayerPrivateKey: feePayerKey})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}
	{

		_, err := intent.Verify(ctx, credential, request.Map())
		if !assert.Falsef(t, err == nil || !strings.Contains(err.Error(), "transaction preflight failed"),
			"Verify() error = %v, want preflight failure", err) {
			return
		}
	}
	if !assert.Lenf(t, rpc.sentRawTxs, 0,
		"expected no broadcast after failed preflight, got %d", len(rpc.sentRawTxs)) {
		return
	}
	if !assert.Lenf(t, rpc.callRequests, 2,
		"expected sender and final-envelope simulations, got %d", len(rpc.callRequests)) {
		return
	}
	assert.Equal(t, 1, store.putIfAbsentCalls)
	assert.Equal(t, 1, store.deleteCalls)

}

func TestChargeFlow_LocalFeePayerSponsorsCurrencyWithoutFeePolicy(t *testing.T) {
	ctx := context.Background()
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:    "0.50",
		Currency:  "0x20c0000000000000000000000000000000000002",
		Recipient: testRecipient,
		Decimals:  6,
		ChainID:   42431,
		FeePayer:  true,
	})
	require.NoError(t, err)

	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc, FeePayerPrivateKey: feePayerKey})
	require.NoError(t, err)

	// The charge currency has no fee-payer policy; the local fee payer pays
	// gas in its allowed fee token instead.
	_, err = intent.Verify(ctx, credential, request.Map())
	require.NoError(t, err)
	require.Len(t, rpc.sentRawTxs, 1)
	broadcast, err := deserializeTestTx(rpc.sentRawTxs[0])
	require.NoError(t, err)
	assert.Equal(t, common.HexToAddress(tempo.PathUSDAddress), broadcast.FeeToken)
}

func TestChargeFlow_CustomFeePayerPolicyAllowsConfiguredToken(t *testing.T) {
	ctx := context.Background()
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:    "0.50",
		Currency:  "0x20c0000000000000000000000000000000000002",
		Recipient: testRecipient,
		Decimals:  6,
		ChainID:   42431,
		FeePayer:  true,
	})
	if !assert.NoErrorf(t, err,
		"NormalizeChargeRequest() error = %v", err) {
		return
	}

	rpc := newMockRPC(request)
	clientMethod := newClientMethod(t, rpc, tempo.CredentialTypeTransaction)
	challenge := buildChallenge(t, request)

	credential, err := clientMethod.CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(),
		RPC:                rpc,
		FeePayerPrivateKey: feePayerKey,
		AllowedFeeTokens:   []string{request.Currency},
		FeePayerPolicy: &FeePayerPolicy{
			MaxFeePerGas:         big.NewInt(10),
			MaxPriorityFeePerGas: big.NewInt(10),
			MaxTotalFee:          big.NewInt(1_000_000),
		},
	})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}
	{

		_, err := intent.Verify(ctx, credential, request.Map())
		if !assert.NoErrorf(t, err,
			"Verify() error = %v", err) {
			return
		}
	}
	if !assert.Lenf(t, rpc.sentRawTxs, 1,
		"expected configured fee token to broadcast once, got %d", len(rpc.sentRawTxs)) {
		return
	}

}

func TestChargeFlow_FeePayerRetrySettlesReceiptForEarlierFeeToken(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, true, nil)
	rpc := newMockRPC(request)
	// The fee payer holds only USDC.e at first, so the first attempt pays gas
	// in it.
	rpc.balances = map[common.Address]*big.Int{usdceToken: big.NewInt(1)}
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
	intent, err := NewIntent(IntentConfig{
		Store:              tempo.NewMemoryStore(),
		RPC:                rpc,
		FeePayerPrivateKey: feePayerKey,
		AllowedFeeTokens:   []string{pathUSDAddress, usdceAddress},
	})
	require.NoError(t, err)

	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorContains(t, err, "outcome is unknown")
	require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
	require.Len(t, rpc.sentRawTxs, 1)
	first, err := deserializeTestTx(rpc.sentRawTxs[0])
	require.NoError(t, err)
	require.Equal(t, usdceToken, first.FeeToken)

	// The included transaction spent the fee payer's USDC.e and the payer's
	// balance, so the retry would pick pathUSD. It finds the recorded
	// USDC.e envelope on chain and settles from its receipt without
	// broadcasting.
	rpc.balances = nil
	rpc.onCall = drainedBalanceCall
	receipt, err := intent.Verify(ctx, credential, request.Map())
	require.NoError(t, err)
	assert.Equal(t, mustTxHash(rpc.sentRawTxs[0]), receipt.Reference)
	assert.Len(t, rpc.sentRawTxs, 1)
}
