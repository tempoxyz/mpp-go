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
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	"github.com/tempoxyz/tempo-go/pkg/keychain"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	chargeclient "github.com/tempoxyz/mpp-go/pkg/tempo/client"
)

const (
	// testPrivateKey is the fixed payer key used across Tempo charge tests.
	testPrivateKey = "0x59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"
	// secondPayerPrivateKey signs credentials for a payer distinct from testPrivateKey.
	secondPayerPrivateKey = "0x5de4111afa1a4b94908f83103eb1f1706367c2e68ca870fc3fb9a804cdab365a"
	// feePayerKey is the co-signer key used for sponsored-transaction tests.
	feePayerKey = "0xdd83cd66cd98801a07e0b7c1a5b02364b369e696da7c0ab444acffea5cca86fc"
	// accessKey is a deterministic test-only key authorized by testPrivateKey.
	accessKey       = "0x0000000000000000000000000000000000000000000000000000000000000003"
	testCurrency    = "0x20c0000000000000000000000000000000000001"
	testRecipient   = "0x70997970c51812dc3a010c7d01b50e0d17dc79c8"
	testRealm       = "api.example.com"
	testReceiptHash = "0x2120c5a4e1f6b7d9c3a8e2f4b6d8a0c2e4f6a8b0c2d4e6f8a0b2c4d6e8f0a2b4"
)

func TestDecodeCallTransferRejectsPaddedCalldata(t *testing.T) {
	t.Parallel()

	amount := big.NewInt(1000000)
	transferData := common.FromHex(tempo.EncodeTransfer(testRecipient, amount))
	if _, ok := decodeCallTransfer(transferData); !assert.True(t, ok,
		"decodeCallTransfer() = false, want true for exact transfer calldata") {
		return
	}
	if _, ok := decodeCallTransfer(append(append([]byte(nil), transferData...), 0x01)); !assert.False(t, ok,
		"decodeCallTransfer() = true, want false for padded transfer calldata") {
		return
	}

	memo := "0x" + strings.Repeat("ab", 32)
	transferWithMemo, err := tempo.EncodeTransferWithMemo(testRecipient, amount, memo)
	if !assert.NoError(t, err,
		"EncodeTransferWithMemo() returned an unexpected error") {
		return
	}
	transferWithMemoData := common.FromHex(transferWithMemo)
	if _, ok := decodeCallTransfer(transferWithMemoData); !assert.True(t, ok,
		"decodeCallTransfer() = false, want true for exact transferWithMemo calldata") {
		return
	}
	if _, ok := decodeCallTransfer(append(append([]byte(nil), transferWithMemoData...), 0x01)); !assert.False(t, ok,
		"decodeCallTransfer() = true, want false for padded transferWithMemo calldata") {
		return
	}
}

type mockRPC struct {
	chainID          uint64
	nonce            uint64
	gasPrice         string
	estimateGas      string
	callResult       string
	receipts         map[string]map[string]any
	sentRawTxs       []string
	callRequests     []map[string]any
	estimateGasCalls []map[string]any
	onCall           func(params ...interface{}) (*temporpc.JSONRPCResponse, error)
	onSend           func(raw string) (string, map[string]any, error)
	onEstimateGas    func(params ...interface{}) (*temporpc.JSONRPCResponse, error)
	onGetReceipt     func(hash string) (*temporpc.JSONRPCResponse, error)
	onGetTransaction func(hash string) (*temporpc.JSONRPCResponse, error)
	// balances answers TIP-20 balanceOf eth_calls by token address; those
	// calls are recorded in balanceCalls, not callRequests or onCall.
	balances     map[common.Address]*big.Int
	balanceCalls []common.Address
	// balanceErrors fails the balanceOf eth_calls of these tokens.
	balanceErrors map[common.Address]bool
}

type recordingStore struct {
	inner            tempo.Store
	deleteErr        error
	deleteCalls      int
	putCalls         int
	putOptions       [][]store.PutOptions
	putIfAbsentCalls int
}

func newRecordingStore() *recordingStore {
	return &recordingStore{inner: tempo.NewMemoryStore()}
}

func (s *recordingStore) Get(ctx context.Context, key string) (string, bool, error) {
	return s.inner.Get(ctx, key)
}

func (s *recordingStore) Put(ctx context.Context, key, value string, options ...store.PutOptions) error {
	s.putCalls++
	s.putOptions = append(s.putOptions, options)
	return s.inner.Put(ctx, key, value, options...)
}

func (s *recordingStore) PutIfAbsent(ctx context.Context, key, value string) (bool, error) {
	s.putIfAbsentCalls++
	return s.inner.PutIfAbsent(ctx, key, value)
}

func (s *recordingStore) Delete(ctx context.Context, key string) error {
	s.deleteCalls++
	if s.deleteErr != nil {
		return s.deleteErr
	}
	return s.inner.Delete(ctx, key)
}

func (m *mockRPC) GetChainID(context.Context) (uint64, error) {
	return m.chainID, nil
}

func (m *mockRPC) GetTransactionCount(context.Context, string) (uint64, error) {
	return m.nonce, nil
}

func (m *mockRPC) SendRawTransaction(_ context.Context, serialized string) (string, error) {
	m.sentRawTxs = append(m.sentRawTxs, serialized)
	if m.onSend == nil {
		return mustTxHash(serialized), nil
	}
	hash, receipt, err := m.onSend(serialized)
	if err != nil {
		return "", err
	}
	if receipt != nil {
		m.receipts[hash] = receipt
	}
	return hash, nil
}

func (m *mockRPC) SendRequest(_ context.Context, method string, params ...interface{}) (*temporpc.JSONRPCResponse, error) {
	switch method {
	case "eth_gasPrice":
		return &temporpc.JSONRPCResponse{Result: m.gasPrice}, nil
	case "eth_estimateGas":
		if len(params) > 0 {
			if callObject, ok := params[0].(map[string]any); ok {
				m.estimateGasCalls = append(m.estimateGasCalls, callObject)
			}
		}
		if m.onEstimateGas != nil {
			return m.onEstimateGas(params...)
		}
		return &temporpc.JSONRPCResponse{Result: m.estimateGas}, nil
	case "eth_call":
		if len(params) > 0 {
			if callObject, ok := params[0].(map[string]any); ok {
				if data, _ := callObject["data"].(string); strings.HasPrefix(data, "0x70a08231") {
					token := common.HexToAddress(callObject["to"].(string))
					m.balanceCalls = append(m.balanceCalls, token)
					if m.balanceErrors[token] {
						return nil, errors.New("balance unavailable")
					}
					balance := m.balances[token]
					if balance == nil {
						balance = new(big.Int)
					}
					return &temporpc.JSONRPCResponse{Result: fmt.Sprintf("0x%064x", balance)}, nil
				}
			}
		}
		if len(params) > 0 {
			if callObject, ok := params[0].(map[string]any); ok {
				m.callRequests = append(m.callRequests, callObject)
			}
		}
		if m.onCall != nil {
			return m.onCall(params...)
		}
		return &temporpc.JSONRPCResponse{Result: m.callResult}, nil
	case "eth_getTransactionReceipt":
		hash := params[0].(string)
		if m.onGetReceipt != nil {
			return m.onGetReceipt(hash)
		}
		return &temporpc.JSONRPCResponse{Result: m.receipts[hash]}, nil
	case "eth_getTransactionByHash":
		if m.onGetTransaction != nil {
			return m.onGetTransaction(params[0].(string))
		}
		return nil, fmt.Errorf("unexpected rpc method %q", method)
	default:
		return nil, fmt.Errorf("unexpected rpc method %q", method)
	}
}

func TestIntentTransactionCredentialLifecycle(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, []tempo.ChargeMode{tempo.ChargeModePull})
	rpc := newMockRPC(request)
	requestMap := request.Map()
	scope := map[string]any{
		"resource": "/paid",
		"route":    "/paid",
	}
	requestMap["_mppx_scope"] = scope
	challenge := nonceChallenge(
		"test-secret-key-minimum-32-byte-secret",
		testRealm,
		tempo.MethodName,
		tempo.IntentCharge,
		requestMap,
		mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)),
	)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, challenge)
	require.NoError(t, err)
	rpc.callRequests = nil
	store := newRecordingStore()
	method, err := New(Config{RPC: rpc, Store: store})
	require.NoError(t, err)
	payment, err := server.New(method, testRealm, "test-secret-key-minimum-32-byte-secret")
	require.NoError(t, err)

	validation, err := payment.ValidateCredential(ctx, credential)
	require.NoError(t, err)
	assert.Equal(t, "pull", validation.Details["mode"])
	assert.Equal(t, credential.Source, validation.Source)
	assert.NotEmpty(t, validation.Details["sender"])
	assert.Equal(t, credential.Payload["signature"], validation.Details["serializedTransaction"])
	assert.Len(t, validation.Details["transfers"], 1)
	assert.Equal(t, scope, validation.Request["_mppx_scope"])
	assert.Empty(t, rpc.sentRawTxs)
	assert.Len(t, rpc.callRequests, 1)
	assert.Zero(t, store.putCalls)
	assert.Zero(t, store.putIfAbsentCalls)
	assert.Zero(t, store.deleteCalls)

	receipt, err := payment.BroadcastCredential(ctx, credential)
	require.NoError(t, err)
	require.Len(t, rpc.sentRawTxs, 1)
	assert.Equal(t, mustTxHash(rpc.sentRawTxs[0]), receipt.Reference)
	assert.Len(t, rpc.callRequests, 3)
	// The replay claim and the broadcast record, deleted after settlement.
	assert.Equal(t, 2, store.putIfAbsentCalls)
	assert.Equal(t, 1, store.deleteCalls)
}

func TestValidationTransferDetailsDistinguishesConfiguredFromWildcardMemo(t *testing.T) {
	request := buildRequest(t, false, []tempo.ChargeMode{tempo.ChargeModePull})
	request.MethodDetails.Splits = []tempo.Split{{
		Amount:    "100000",
		Recipient: "0x3c44cdddb6a900fa2b585dd299e03d12fa4293bc",
	}}

	// Without methodDetails.memo, the primary's attribution memo is optional
	// for pull credentials and required for push credentials.
	details := validationTransferDetails(request, false)
	require.Len(t, details, 2)
	assert.Equal(t, true, details[0]["allowAnyMemo"])
	assert.NotContains(t, details[0], "memo")
	assert.Equal(t, true, details[1]["allowAnyMemo"])

	details = validationTransferDetails(request, true)
	require.Len(t, details, 2)
	assert.Equal(t, true, details[0]["requireAttribution"])
	assert.NotContains(t, details[0], "allowAnyMemo")
	assert.Equal(t, true, details[1]["allowAnyMemo"])

	memo := "0x" + strings.Repeat("ab", 32)
	request.MethodDetails.Memo = memo
	details = validationTransferDetails(request, false)
	require.Len(t, details, 2)
	assert.Equal(t, memo, details[0]["memo"])
	assert.NotContains(t, details[0], "allowAnyMemo")
	assert.NotContains(t, details[0], "requireAttribution")
	// Push credentials still need the attribution memo; validateHash
	// refuses them on routes with methodDetails.memo.
	details = validationTransferDetails(request, true)
	require.Len(t, details, 2)
	assert.Equal(t, true, details[0]["requireAttribution"])
	assert.NotContains(t, details[0], "memo")
}

func TestIntentValidateTransactionRejectsFailedSimulationWithoutMutation(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, []tempo.ChargeMode{tempo.ChargeModePull})
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	rpc.callRequests = nil
	rpc.onCall = func(...interface{}) (*temporpc.JSONRPCResponse, error) {
		return temporpc.NewJSONRPCErrorResponse(1, temporpc.InvalidTransactionType, "execution reverted", nil), nil
	}
	store := newRecordingStore()
	intent, err := NewIntent(IntentConfig{RPC: rpc, Store: store})
	require.NoError(t, err)

	_, err = intent.Validate(ctx, credential, request.Map())
	require.ErrorContains(t, err, "transaction preflight failed")
	assert.Empty(t, rpc.sentRawTxs)
	assert.Len(t, rpc.callRequests, 1)
	assert.Zero(t, store.putIfAbsentCalls)
	assert.Zero(t, store.deleteCalls)
}

func TestIntentBroadcastRejectsCredentialExpiringDuringValidation(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, []tempo.ChargeMode{tempo.ChargeModePull})
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	rpc.callRequests = nil
	rpc.onCall = func(...interface{}) (*temporpc.JSONRPCResponse, error) {
		credential.Challenge.Expires = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
		return &temporpc.JSONRPCResponse{Result: rpc.callResult}, nil
	}
	store := newRecordingStore()
	intent, err := NewIntent(IntentConfig{RPC: rpc, Store: store})
	require.NoError(t, err)

	_, err = intent.Broadcast(ctx, credential, request.Map())
	require.ErrorContains(t, err, "expired")
	assert.Len(t, rpc.callRequests, 1)
	assert.Empty(t, rpc.sentRawTxs)
	assert.Zero(t, store.putIfAbsentCalls)
	assert.Zero(t, store.deleteCalls)
}

func TestIntentBroadcastSurfacesSponsoredReplayReleaseFailure(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, true, []tempo.ChargeMode{tempo.ChargeModePull})
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	rpc.callRequests = nil
	simulations := 0
	rpc.onCall = func(...interface{}) (*temporpc.JSONRPCResponse, error) {
		simulations++
		if simulations == 2 {
			credential.Challenge.Expires = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
		}
		return &temporpc.JSONRPCResponse{Result: rpc.callResult}, nil
	}
	store := newRecordingStore()
	store.deleteErr = errors.New("delete unavailable")
	intent, err := NewIntent(IntentConfig{
		RPC:                rpc,
		Store:              store,
		FeePayerPrivateKey: feePayerKey,
	})
	require.NoError(t, err)

	_, err = intent.Broadcast(ctx, credential, request.Map())
	require.ErrorContains(t, err, "expired")
	require.ErrorContains(t, err, "failed to release replay claim: delete unavailable")
	assert.Len(t, rpc.callRequests, 2)
	assert.Empty(t, rpc.sentRawTxs)
	assert.Equal(t, 1, store.putIfAbsentCalls)
	assert.Equal(t, 1, store.deleteCalls)
}

func TestIntentValidatePushAndProofCredentialsDoesNotConsumeReplayState(t *testing.T) {
	tests := []struct {
		name           string
		credentialType tempo.CredentialType
		prepareRequest func(tempo.ChargeRequest) tempo.ChargeRequest
		wantMode       string
	}{
		{
			name:           "push",
			credentialType: tempo.CredentialTypeHash,
			prepareRequest: func(request tempo.ChargeRequest) tempo.ChargeRequest {
				request.MethodDetails.SupportedModes = []tempo.ChargeMode{tempo.ChargeModePush}
				return request
			},
			wantMode: "push",
		},
		{
			name:           "proof",
			credentialType: tempo.CredentialTypeProof,
			prepareRequest: func(request tempo.ChargeRequest) tempo.ChargeRequest {
				request.Amount = "0"
				return request
			},
			wantMode: "proof",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			request := tt.prepareRequest(buildRequest(t, false, nil))
			rpc := newMockRPC(request)
			credential, err := newClientMethod(t, rpc, tt.credentialType).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			store := newRecordingStore()
			intent, err := NewIntent(IntentConfig{RPC: rpc, Store: store})
			require.NoError(t, err)

			for range 2 {
				validation, err := intent.Validate(ctx, credential, request.Map())
				require.NoError(t, err)
				assert.Equal(t, tt.wantMode, validation.Details["mode"])
			}
			assert.Zero(t, store.putIfAbsentCalls)

			_, err = intent.Broadcast(ctx, credential, request.Map())
			require.NoError(t, err)
			assert.Equal(t, 1, store.putIfAbsentCalls)

			// Replays are rejected before verification, by Validate too.
			for _, call := range []func(context.Context, *mpp.Credential, map[string]any) error{
				func(ctx context.Context, credential *mpp.Credential, request map[string]any) error {
					_, err := intent.Validate(ctx, credential, request)
					return err
				},
				func(ctx context.Context, credential *mpp.Credential, request map[string]any) error {
					_, err := intent.Broadcast(ctx, credential, request)
					return err
				},
			} {
				err = call(ctx, credential, request.Map())
				require.ErrorContains(t, err, "already used")
				var replayed *mpp.PaymentError
				require.ErrorAs(t, err, &replayed)
				assert.Equal(t, http.StatusPaymentRequired, replayed.Status)
				assert.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
			}
			assert.Equal(t, 1, store.putIfAbsentCalls)
		})
	}
}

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

func TestChargeFlow_ProofCredentialWithAccessKey(t *testing.T) {
	ctx := context.Background()
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:    "0",
		Currency:  testCurrency,
		Recipient: testRecipient,
		Decimals:  6,
		ChainID:   42431,
	})
	if !assert.NoErrorf(t, err,
		"NormalizeChargeRequest() error = %v", err) {
		return
	}

	rpc := newMockRPC(request)
	challenge := buildChallenge(t, request)

	rootSigner, err := temposigner.NewSigner(testPrivateKey)
	if !assert.NoErrorf(t, err,
		"NewSigner(root) error = %v", err) {
		return
	}

	accessKey, err := temposigner.NewSigner(feePayerKey)
	if !assert.NoErrorf(t, err,
		"NewSigner(access key) error = %v", err) {
		return
	}
	proofHash, err := tempo.ProofTypedDataHash(42431, rootSigner.Address(), challenge.ID, challenge.Realm)
	if !assert.NoErrorf(t, err,
		"ProofTypedDataHash() error = %v", err) {
		return
	}

	v2Payload := make([]byte, 0, 1+len(proofHash.Bytes())+common.AddressLength)
	v2Payload = append(v2Payload, keychain.KeychainSignatureType)
	v2Payload = append(v2Payload, proofHash.Bytes()...)
	v2Payload = append(v2Payload, rootSigner.Address().Bytes()...)
	innerSignature, err := accessKey.Sign(crypto.Keccak256Hash(v2Payload))
	if !assert.NoErrorf(t, err,
		"accessKey.Sign() error = %v", err) {
		return
	}

	rpc.callResult = encodeActiveKeyInfo(accessKey.Address(), time.Now().Add(time.Hour).Unix())

	credential := &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload: tempo.ChargeCredentialPayload{
			Type:      tempo.CredentialTypeProof,
			Signature: hexutil.Encode(mustKeychainSignature(t, innerSignature, rootSigner.Address())),
		}.Map(),
		Source: tempo.ProofSource(42431, rootSigner.Address()),
	}

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}

	receipt, err := intent.Verify(ctx, credential, request.Map())
	if !assert.NoErrorf(t, err,
		"Verify() error = %v", err) {
		return
	}
	if !assert.Equalf(t, challenge.ID, receipt.Reference,
		"receipt reference = %q, want %q", receipt.Reference, challenge.ID) {
		return
	}

}

// A stored expiry of 0 is not a live key: mppx requires expiry > now.
func TestChargeFlow_ProofCredentialRejectsAccessKeyWithZeroExpiry(t *testing.T) {
	ctx := context.Background()
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:    "0",
		Currency:  testCurrency,
		Recipient: testRecipient,
		Decimals:  6,
		ChainID:   42431,
	})
	if !assert.NoErrorf(t, err,
		"NormalizeChargeRequest() error = %v", err) {
		return
	}

	rpc := newMockRPC(request)
	challenge := buildChallenge(t, request)

	rootSigner, err := temposigner.NewSigner(testPrivateKey)
	if !assert.NoErrorf(t, err,
		"NewSigner(root) error = %v", err) {
		return
	}

	accessKey, err := temposigner.NewSigner(feePayerKey)
	if !assert.NoErrorf(t, err,
		"NewSigner(access key) error = %v", err) {
		return
	}
	proofHash, err := tempo.ProofTypedDataHash(42431, rootSigner.Address(), challenge.ID, challenge.Realm)
	if !assert.NoErrorf(t, err,
		"ProofTypedDataHash() error = %v", err) {
		return
	}

	v2Payload := make([]byte, 0, 1+len(proofHash.Bytes())+common.AddressLength)
	v2Payload = append(v2Payload, keychain.KeychainSignatureType)
	v2Payload = append(v2Payload, proofHash.Bytes()...)
	v2Payload = append(v2Payload, rootSigner.Address().Bytes()...)
	innerSignature, err := accessKey.Sign(crypto.Keccak256Hash(v2Payload))
	if !assert.NoErrorf(t, err,
		"accessKey.Sign() error = %v", err) {
		return
	}

	rpc.callResult = encodeActiveKeyInfo(accessKey.Address(), 0)

	credential := &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload: tempo.ChargeCredentialPayload{
			Type:      tempo.CredentialTypeProof,
			Signature: hexutil.Encode(mustKeychainSignature(t, innerSignature, rootSigner.Address())),
		}.Map(),
		Source: tempo.ProofSource(42431, rootSigner.Address()),
	}

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}

	_, err = intent.Verify(ctx, credential, request.Map())
	assert.ErrorContains(t, err, "proof signature does not match source")
}

func TestChargeFlow_HashCredentialRejectsExtraTransferLogs(t *testing.T) {
	ctx := context.Background()
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:         "0.50",
		Currency:       testCurrency,
		Recipient:      testRecipient,
		Decimals:       6,
		ChainID:        42431,
		SupportedModes: []tempo.ChargeMode{tempo.ChargeModePush},
		Splits: []tempo.SplitParams{{
			Amount:    "0.10",
			Recipient: "0x3c44cdddb6a900fa2b585dd299e03d12fa4293bc",
		}},
	})
	if !assert.NoErrorf(t, err,
		"NormalizeChargeRequest() error = %v", err) {
		return
	}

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
		receipt := buildReceipt(raw, request, sender)
		logs := append([]any(nil), receipt["logs"].([]any)...)
		logs = append(logs, transferLog(request.Currency, sender.Hex(), request.Recipient, big.NewInt(1), ""))
		receipt["logs"] = logs
		return mustTxHash(raw), receipt, nil
	}
	clientMethod := newClientMethod(t, rpc, tempo.CredentialTypeHash)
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

	if _, err := intent.Verify(ctx, credential, request.Map()); err == nil || !strings.Contains(err.Error(), "does not satisfy") {
		assert.Failf(t, "", "Verify() error = %v, want receipt mismatch", err)
		return
	}
}

func TestChargeFlow_HashCredentialIgnoresFeeControllerLogs(t *testing.T) {
	ctx := context.Background()
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:         "0.50",
		Currency:       testCurrency,
		Recipient:      testRecipient,
		Decimals:       6,
		ChainID:        42431,
		SupportedModes: []tempo.ChargeMode{tempo.ChargeModePush},
	})
	if !assert.NoErrorf(t, err,
		"NormalizeChargeRequest() error = %v", err) {
		return
	}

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
		receipt := buildReceipt(raw, request, sender)
		logs := append([]any(nil), receipt["logs"].([]any)...)
		logs = append(logs, transferLog(request.Currency, sender.Hex(), "0xfeec000000000000000000000000000000000000", big.NewInt(1), ""))
		receipt["logs"] = logs
		return mustTxHash(raw), receipt, nil
	}
	clientMethod := newClientMethod(t, rpc, tempo.CredentialTypeHash)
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

	if _, err := intent.Verify(ctx, credential, request.Map()); err != nil {
		assert.Failf(t, "", "Verify() error = %v", err)
		return
	}
}

func TestMatchTransfers_RejectsConflictingSplitAttributionMemos(t *testing.T) {
	t.Parallel()

	const (
		challengeID    = "challenge-1"
		splitRecipient = "0x3c44cdddb6a900fa2b585dd299e03d12fa4293bc"
	)
	bound := tempo.EncodeAttribution(testRealm, "", challengeID)
	memos := map[string]string{
		"bound":           bound,
		"other challenge": tempo.EncodeAttribution(testRealm, "", "other-challenge"),
		"other realm":     tempo.EncodeAttribution("other.example.com", "", challengeID),
		"other client":    tempo.EncodeAttribution(testRealm, "another-client", challengeID),
		"uppercase":       "0x" + strings.ToUpper(strings.TrimPrefix(bound, "0x")),
		"custom":          "0x" + strings.Repeat("ab", 32),
		"plain":           "",
	}
	expected := expectedTransfers(tempo.ChargeRequest{
		Amount:    "1000000",
		Recipient: testRecipient,
		MethodDetails: tempo.MethodDetails{
			Splits: []tempo.Split{{Amount: "200000", Recipient: splitRecipient}},
		},
	})

	tests := []struct {
		primary, split string
		accepted       bool
	}{
		{"bound", "plain", true},
		{"bound", "bound", true},
		{"bound", "other client", true},
		{"bound", "uppercase", true},
		{"bound", "custom", true},
		{"bound", "other challenge", false},
		{"other challenge", "bound", false},
		// Another realm's attribution memo is rejected too: that realm
		// could accept the same transfer as a push credential.
		{"bound", "other realm", false},
		{"other realm", "bound", false},
		{"other challenge", "plain", false},
		{"other realm", "plain", false},
		// The primary's attribution memo is optional.
		{"plain", "plain", true},
		{"custom", "plain", true},
		{"custom", "custom", true},
		{"plain", "other challenge", false},
	}
	for _, tt := range tests {
		t.Run(tt.primary+"/"+tt.split, func(t *testing.T) {
			t.Parallel()
			transfer := func(amount, recipient, memo string) decodedTransfer {
				return decodedTransfer{amount: amount, recipient: recipient, hasMemo: memo != "", memo: memo}
			}
			actual := []decodedTransfer{
				transfer("800000", testRecipient, memos[tt.primary]),
				transfer("200000", splitRecipient, memos[tt.split]),
			}
			assert.Equal(t, tt.accepted, matchTransfers(actual, expected, testRealm, challengeID))
		})
	}
}

func TestMatchTransfers_AcceptsConfiguredAttributionShapedSplitMemo(t *testing.T) {
	t.Parallel()

	const (
		challengeID    = "challenge-1"
		splitRecipient = "0x3c44cdddb6a900fa2b585dd299e03d12fa4293bc"
	)
	// A server-configured split memo is static, so it can never carry this
	// challenge's nonce even when it has the attribution layout.
	configured := tempo.EncodeAttribution("partner.example.com", "", "partner-challenge")
	expected := expectedTransfers(tempo.ChargeRequest{
		Amount:    "1000000",
		Recipient: testRecipient,
		MethodDetails: tempo.MethodDetails{
			Splits: []tempo.Split{{Amount: "200000", Recipient: splitRecipient, Memo: configured}},
		},
	})
	actual := []decodedTransfer{
		{amount: "800000", recipient: testRecipient, hasMemo: true, memo: tempo.EncodeAttribution(testRealm, "", challengeID)},
		{amount: "200000", recipient: splitRecipient, hasMemo: true, memo: configured},
	}
	assert.True(t, matchTransfers(actual, expected, testRealm, challengeID))

	actual[1].memo = tempo.EncodeAttribution("partner.example.com", "", "other-challenge")
	assert.False(t, matchTransfers(actual, expected, testRealm, challengeID))
}

func TestChargeFlow_HashCredentialRejectsReplayWithAlternateSpelling(t *testing.T) {
	ctx := context.Background()
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:         "0.50",
		Currency:       testCurrency,
		Recipient:      testRecipient,
		Decimals:       6,
		ChainID:        42431,
		SupportedModes: []tempo.ChargeMode{tempo.ChargeModePush},
	})
	if !assert.NoErrorf(t, err,
		"NormalizeChargeRequest() error = %v", err) {
		return
	}

	rpc := newMockRPC(request)
	// Nodes look receipts up by value, so every spelling of the hash resolves
	// to the same receipt; the replay key must not depend on the spelling.
	rpc.onGetReceipt = func(hash string) (*temporpc.JSONRPCResponse, error) {
		normalized := strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(hash, "0x"), "0X"))
		return &temporpc.JSONRPCResponse{Result: rpc.receipts["0x"+normalized]}, nil
	}
	challenge := buildChallenge(t, request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeHash).CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	if !��h��.���z�������=ם��׬���i���k�{^w^8׽��׬�v���]��Z��-u�불��jw�j���r�^�������\o�s]>�v����������o�Z�K?o�-se�����a�Wl��