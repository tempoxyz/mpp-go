package chargeserver

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	"github.com/tempoxyz/tempo-go/pkg/keychain"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/internal/expiring"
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

// recordingStore counts the verifier's store calls: replay claims
// (TryClaim), their releases (ReleaseClaim), Updates (broadcast records and
// settled records), Puts and Deletes.
type recordingStore struct {
	inner        *tempo.MemoryStore
	deleteErr    error
	releaseErr   error
	deleteCalls  int
	putCalls     int
	putOptions   [][]store.PutOptions
	putOwnExpiry []bool
	claimCalls   int
	releaseCalls int
	updateCalls  int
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
	s.putOwnExpiry = append(s.putOwnExpiry, expiring.OwnExpiry(ctx))
	return s.inner.Put(ctx, key, value, options...)
}

func (s *recordingStore) Update(ctx context.Context, key string, fn store.UpdateFunc) (any, error) {
	s.updateCalls++
	return s.inner.Update(ctx, key, fn)
}

func (s *recordingStore) TryClaim(ctx context.Context, key string, expires time.Time, owner ...string) (bool, error) {
	s.claimCalls++
	return s.inner.TryClaim(ctx, key, expires, owner...)
}

func (s *recordingStore) ReleaseClaim(ctx context.Context, key, owner string) error {
	s.releaseCalls++
	if s.releaseErr != nil {
		return s.releaseErr
	}
	return s.inner.ReleaseClaim(ctx, key, owner)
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
	assert.Zero(t, store.claimCalls)
	assert.Zero(t, store.updateCalls)
	assert.Zero(t, store.deleteCalls)

	receipt, err := payment.BroadcastCredential(ctx, credential)
	require.NoError(t, err)
	require.Len(t, rpc.sentRawTxs, 1)
	assert.Equal(t, mustTxHash(rpc.sentRawTxs[0]), receipt.Reference)
	assert.Len(t, rpc.callRequests, 3)
	// The replay claim and the broadcast record, deleted after settlement.
	assert.Equal(t, 1, store.claimCalls)
	assert.Equal(t, 1, store.updateCalls)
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
	assert.Zero(t, store.claimCalls)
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
	assert.Zero(t, store.claimCalls)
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
	store.releaseErr = errors.New("release unavailable")
	intent, err := NewIntent(IntentConfig{
		RPC:                rpc,
		Store:              store,
		FeePayerPrivateKey: feePayerKey,
	})
	require.NoError(t, err)

	_, err = intent.Broadcast(ctx, credential, request.Map())
	require.ErrorContains(t, err, "expired")
	require.ErrorContains(t, err, "failed to release replay claim: release unavailable")
	assert.Len(t, rpc.callRequests, 2)
	assert.Empty(t, rpc.sentRawTxs)
	assert.Equal(t, 1, store.claimCalls)
	assert.Equal(t, 1, store.releaseCalls)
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
			assert.Zero(t, store.claimCalls)

			_, err = intent.Broadcast(ctx, credential, request.Map())
			require.NoError(t, err)
			assert.Equal(t, 1, store.claimCalls)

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
			assert.Equal(t, 1, store.claimCalls)
		})
	}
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

func TestChargeFlow_RejectsMalformedCredentialSource(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	clientMethod := newClientMethod(t, rpc, tempo.CredentialTypeTransaction)
	challenge := buildChallenge(t, request)

	credential, err := clientMethod.CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	credential.Source = "not-a-did"

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}

	if _, err := intent.Verify(ctx, credential, request.Map()); err == nil || !strings.Contains(err.Error(), "credential source is invalid") {
		assert.Failf(t, "", "Verify() error = %v, want invalid credential source", err)
		return
	}
}

func TestChargeFlow_ProofCredentialRejectsDifferentRealm(t *testing.T) {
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
	clientMethod := newClientMethod(t, rpc, tempo.CredentialTypeProof)
	challenge := buildChallenge(t, request)

	credential, err := clientMethod.CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	credential.Challenge.Realm = "other.example.com"

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}
	{

		_, err := intent.Verify(ctx, credential, request.Map())
		if !assert.Falsef(t, err == nil || !strings.Contains(err.Error(), "proof signature does not match source"),
			"Verify() error = %v, want proof signature mismatch", err) {
			return
		}
	}

}

func newClientMethod(t *testing.T, rpc tempo.RPCClient, credentialType tempo.CredentialType) *chargeclient.Method {
	t.Helper()
	method, err := chargeclient.New(chargeclient.Config{PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil },
		PrivateKey:     testPrivateKey,
		RPC:            rpc,
		ChainID:        42431,
		CredentialType: credentialType,
	})
	if !assert.NoErrorf(t, err,
		"tempo/client.New() error = %v", err) {
		return *new(*chargeclient.Method)
	}

	return method
}

func buildRequest(t *testing.T, feePayer bool, modes []tempo.ChargeMode) tempo.ChargeRequest {
	t.Helper()
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:         "0.50",
		Currency:       testCurrency,
		Recipient:      testRecipient,
		Decimals:       6,
		ChainID:        42431,
		FeePayer:       feePayer,
		SupportedModes: modes,
	})
	if !assert.NoErrorf(t, err,
		"NormalizeChargeRequest() error = %v", err) {
		return *new(tempo.ChargeRequest)
	}

	return request
}

func buildChallenge(t *testing.T, request tempo.ChargeRequest) *mpp.Challenge {
	t.Helper()
	return nonceChallenge(
		"secret-key",
		testRealm,
		tempo.MethodName,
		tempo.IntentCharge,
		request.Map(),
		mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)),
	)
}

func newMockRPC(request tempo.ChargeRequest) *mockRPC {
	rpc := &mockRPC{
		chainID:     42431,
		nonce:       7,
		gasPrice:    "0x1",
		estimateGas: "0x5208",
		receipts:    map[string]map[string]any{},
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
	return rpc
}

func buildReceipt(raw string, request tempo.ChargeRequest, sender common.Address) map[string]any {
	tx, _ := deserializeTestTx(raw)
	logs := make([]any, 0, len(tx.Calls)*2)
	for _, call := range tx.Calls {
		callData := common.Bytes2Hex(call.Data)
		amount := new(big.Int)
		amount.SetString(callData[72:136], 16)
		recipient := common.HexToAddress("0x" + callData[32:72]).Hex()
		if strings.HasPrefix(callData, tempo.TransferWithMemoSelector) {
			logs = append(logs, transferLog(request.Currency, sender.Hex(), recipient, amount, ""))
			logs = append(logs, transferLog(request.Currency, sender.Hex(), recipient, amount, "0x"+callData[136:200]))
			continue
		}
		logs = append(logs, transferLog(request.Currency, sender.Hex(), recipient, amount, ""))
	}
	return map[string]any{
		"transactionHash": mustTxHash(raw),
		"status":          "0x1",
		"logs":            logs,
	}
}

func transferLog(currency, sender, recipient string, amount *big.Int, memo string) map[string]any {
	topics := []any{
		tempo.TransferTopic.Hex(),
		addressTopic(sender),
		addressTopic(recipient),
	}
	if memo != "" {
		topics[0] = tempo.TransferWithMemoTopic.Hex()
		topics = append(topics, memo)
	}
	return map[string]any{
		"address": currency,
		"topics":  topics,
		"data":    fmt.Sprintf("0x%064x", amount),
	}
}

func encodeActiveKeyInfo(accessKey common.Address, expiry int64) string {
	result := make([]byte, 160)
	copy(result[44:64], accessKey.Bytes())
	new(big.Int).SetInt64(expiry).FillBytes(result[64:96])
	return hexutil.Encode(result)
}

func addressTopic(address string) string {
	return fmt.Sprintf("0x%064s", strings.TrimPrefix(strings.ToLower(address), "0x"))
}

func init() {
	_, _ = temposigner.NewSigner(testPrivateKey)
}

func TestChargeFlow_TransactionCredentialSourceMustMatchSenderAndChain(t *testing.T) {
	ctx := context.Background()
	// No chainId in the challenge: the source must match the RPC's chain.
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:    "0.50",
		Currency:  testCurrency,
		Recipient: testRecipient,
		Decimals:  6,
	})
	require.NoError(t, err)
	require.Nil(t, request.MethodDetails.ChainID)
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	sender, err := parseSourceDID(credential.Source)
	require.NoError(t, err)
	require.NotNil(t, sender)

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	require.NoError(t, err)

	cases := []struct {
		name   string
		source string
		want   string
	}{
		{
			name:   "different sender",
			source: tempo.ProofSource(int64(rpc.chainID), common.HexToAddress("0x00000000000000000000000000000000000000a2")),
			want:   "credential source does not match transaction signer",
		},
		{
			name:   "different chain",
			source: tempo.ProofSource(int64(rpc.chainID)+1, common.HexToAddress(sender.address)),
			want:   "credential source chain id does not match the challenge",
		},
		{
			name:   "malformed",
			source: "invalid-source",
			want:   "credential source is invalid",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tampered := *credential
			tampered.Source = tc.source
			_, err := intent.Validate(ctx, &tampered, request.Map())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	assert.Empty(t, rpc.sentRawTxs)

	_, err = intent.Validate(ctx, credential, request.Map())
	require.NoError(t, err)
}

// mustTxHash returns the hash a node derives for a raw Tempo transaction.
func mustTxHash(raw string) string {
	hash, err := tempotx.ComputeHash(raw)
	if err != nil {
		panic(err)
	}
	return hash.Hex()
}

func mustKeychainSignature(t *testing.T, inner *temposigner.Signature, root common.Address) []byte {
	t.Helper()
	envelope, err := keychain.BuildKeychainSignature(inner, root)
	require.NoError(t, err)
	return envelope
}

// deserializeTestTx decodes a transaction the client produced, stripping the
// "<sender> feefeefeefee" trailer a sponsored one carries, which tempo-go
// does not decode.
func deserializeTestTx(raw string) (*tempotx.Tx, error) {
	const marker = "feefeefeefee"
	if strings.HasSuffix(raw, marker) && len(raw) > 2+40+len(marker) {
		sender := raw[len(raw)-len(marker)-40 : len(raw)-len(marker)]
		tx, err := tempotx.Deserialize(raw[:len(raw)-len(marker)-40])
		if err != nil {
			return nil, err
		}
		tx.From = common.HexToAddress(sender)
		return tx, nil
	}
	return tempotx.Deserialize(raw)
}
