package chargeserver

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	"github.com/tempoxyz/tempo-go/pkg/keychain"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// preAuthorizedChain answers the reads of a TIP-1165 pre-authorized proof:
// AccountKeychain getKey, isAdminKey and isKeyAuthorizationWitnessBurned,
// SignatureVerifier verify (checked for real) and the latest block.
type preAuthorizedChain struct {
	*mockRPC
	timestamp uint64
	// storedKey and revoked are getKey's answer for any key.
	storedKey     common.Address
	storedExpiry  int64
	revoked       bool
	rootRetired   bool
	witnessBurned bool
	failReads     bool
}

func (c *preAuthorizedChain) SendRequest(ctx context.Context, method string, params ...interface{}) (*temporpc.JSONRPCResponse, error) {
	if method == "eth_getBlockByNumber" {
		return &temporpc.JSONRPCResponse{Result: map[string]any{"timestamp": hexutil.EncodeUint64(c.timestamp)}}, nil
	}
	return c.mockRPC.SendRequest(ctx, method, params...)
}

func boolResult(value bool) *temporpc.JSONRPCResponse {
	if value {
		return &temporpc.JSONRPCResponse{Result: fmt.Sprintf("0x%064x", 1)}
	}
	return &temporpc.JSONRPCResponse{Result: fmt.Sprintf("0x%064x", 0)}
}

func newPreAuthorizedChain(t *testing.T, request tempo.ChargeRequest, root common.Address) *preAuthorizedChain {
	t.Helper()
	chain := &preAuthorizedChain{mockRPC: newMockRPC(request), timestamp: uint64(time.Now().Unix())}
	chain.onCall = func(params ...interface{}) (*temporpc.JSONRPCResponse, error) {
		if chain.failReads {
			return nil, errors.New("connection refused")
		}
		call := params[0].(map[string]any)
		to := common.HexToAddress(call["to"].(string))
		data := common.FromHex(call["data"].(string))
		selector := hexutil.Encode(data[:4])
		switch {
		case to == keychain.GetKeychainAddress() && selector == keychain.GetKeySelector:
			result := make([]byte, 160)
			copy(result[44:64], chain.storedKey.Bytes())
			big.NewInt(chain.storedExpiry).FillBytes(result[64:96])
			if chain.revoked {
				result[159] = 1
			}
			return &temporpc.JSONRPCResponse{Result: hexutil.Encode(result)}, nil
		case to == keychain.GetKeychainAddress() && selector == keychain.IsAdminKeySelector:
			account := common.BytesToAddress(data[4:36])
			key := common.BytesToAddress(data[36:68])
			return boolResult(account == key && !(account == root && chain.rootRetired)), nil
		case to == keychain.GetKeychainAddress() && selector == keychain.IsKeyAuthorizationWitnessBurnedSelector:
			return boolResult(chain.witnessBurned), nil
		case to == keychain.GetSignatureVerifierAddress() && selector == hexutil.Encode(signatureVerifySelector):
			signer := common.BytesToAddress(data[4:36])
			digest := common.BytesToHash(data[36:68])
			length := new(big.Int).SetBytes(data[100:132]).Int64()
			recovered, _, err := temposigner.RecoverPrimitive(digest, data[132:132+length])
			return boolResult(err == nil && recovered == signer), nil
		}
		return &temporpc.JSONRPCResponse{Error: &temporpc.JSONRPCError{Code: 3, Message: "execution reverted"}}, nil
	}
	return chain
}

// wrapPreAuthorized builds rlp([keychainSignature, signedAuthorization]) || magic.
func wrapPreAuthorized(t *testing.T, keychainSignature []byte, authorization []interface{}) []byte {
	t.Helper()
	encoded, err := rlp.EncodeToBytes([]interface{}{keychainSignature, authorization})
	require.NoError(t, err)
	return append(encoded, preAuthorizedMagic...)
}

// As mppx: a zero-amount proof from an access key the chain has not
// registered verifies with a TIP-1165 pre-authorized signature carrying the
// root key's authorization.
func TestPreAuthorizedProof(t *testing.T) {
	rootSigner, err := temposigner.NewSigner(accessRootKey)
	require.NoError(t, err)
	keySigner, err := temposigner.NewSigner(accessKeyKey)
	require.NoError(t, err)
	otherSigner, err := temposigner.NewSigner("0x7c852118294e51e653712a81e05800f419141751be58f605c371e15141b007a6")
	require.NoError(t, err)
	root, key := rootSigner.Address(), keySigner.Address()
	require.NotEqual(t, root, otherSigner.Address())
	now := time.Now().Unix()

	authorize := func(chainID uint64, expiry uint64, signer *temposigner.Signer) func(*testing.T, []byte) []byte {
		return func(t *testing.T, keychainSignature []byte) []byte {
			authorization, err := keychain.NewKeyAuthorization(chainID, keychain.SignatureTypeSecp256k1, key).WithExpiry(expiry).Sign(signer)
			require.NoError(t, err)
			return wrapPreAuthorized(t, keychainSignature, authorization)
		}
	}
	witnessed := func(t *testing.T, keychainSignature []byte) []byte {
		authorization, err := keychain.NewKeyAuthorization(42431, keychain.SignatureTypeSecp256k1, key).
			WithWitness(common.Hash{1}).Sign(rootSigner)
		require.NoError(t, err)
		return wrapPreAuthorized(t, keychainSignature, authorization)
	}
	valid := authorize(42431, 0, rootSigner)

	for _, tc := range []struct {
		name  string
		wrap  func(*testing.T, []byte) []byte
		chain func(*preAuthorizedChain)
		// wantErr is empty when the proof verifies.
		wantErr string
	}{
		{name: "unregistered access key", wrap: valid},
		{name: "unexpired key authorization", wrap: authorize(42431, uint64(now+3600), rootSigner)},
		{name: "unburned witness", wrap: witnessed},
		{
			name:  "registered access key",
			wrap:  valid,
			chain: func(c *preAuthorizedChain) { c.storedKey, c.storedExpiry = key, now+3600 },
		},
		{
			name:    "key authorization signed by another root key",
			wrap:    authorize(42431, 0, otherSigner),
			wantErr: "proof signature does not match source",
		},
		{
			name:    "key authorization for another chain",
			wrap:    authorize(42432, 0, rootSigner),
			wantErr: "proof signature does not match source",
		},
		{
			name:    "expired key authorization",
			wrap:    authorize(42431, uint64(now-60), rootSigner),
			wantErr: "proof signature does not match source",
		},
		{
			name:    "access key revoked on chain",
			wrap:    valid,
			chain:   func(c *preAuthorizedChain) { c.storedKey, c.storedExpiry, c.revoked = key, now+3600, true },
			wantErr: "proof signature does not match source",
		},
		{
			name:    "access key expired on chain",
			wrap:    valid,
			chain:   func(c *preAuthorizedChain) { c.storedKey, c.storedExpiry = key, now-60 },
			wantErr: "proof signature does not match source",
		},
		{
			name:    "retired root key",
			wrap:    valid,
			chain:   func(c *preAuthorizedChain) { c.rootRetired = true },
			wantErr: "proof signature does not match source",
		},
		{
			name:    "burned witness",
			wrap:    witnessed,
			chain:   func(c *preAuthorizedChain) { c.witnessBurned = true },
			wantErr: "proof signature does not match source",
		},
		{
			name: "keychain signature for another account",
			wrap: func(t *testing.T, keychainSignature []byte) []byte {
				other := append([]byte(nil), keychainSignature...)
				copy(other[1:21], otherSigner.Address().Bytes())
				return valid(t, other)
			},
			wantErr: "proof signature does not match source",
		},
		{
			name: "trailing bytes after the RLP list",
			wrap: func(t *testing.T, keychainSignature []byte) []byte {
				wrapped := valid(t, keychainSignature)
				body := wrapped[:len(wrapped)-len(preAuthorizedMagic)]
				return append(append(body, 0x00), preAuthorizedMagic...)
			},
			wantErr: "proof signature does not match source",
		},
		{
			name: "three-item list",
			wrap: func(t *testing.T, keychainSignature []byte) []byte {
				authorization, err := keychain.NewKeyAuthorization(42431, keychain.SignatureTypeSecp256k1, key).Sign(rootSigner)
				require.NoError(t, err)
				encoded, err := rlp.EncodeToBytes([]interface{}{keychainSignature, authorization, []byte{}})
				require.NoError(t, err)
				return append(encoded, preAuthorizedMagic...)
			},
			wantErr: "proof signature does not match source",
		},
		{
			name: "keychain V1 signature",
			wrap: func(t *testing.T, keychainSignature []byte) []byte {
				v1 := append([]byte(nil), keychainSignature...)
				v1[0] = temposigner.SignatureTypeKeychainV1
				return valid(t, v1)
			},
			wantErr: "proof signature does not match source",
		},
		{
			name:    "failed read",
			wrap:    valid,
			chain:   func(c *preAuthorizedChain) { c.failReads = true },
			wantErr: "failed to verify proof signature",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
				Amount: "0", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431,
			})
			require.NoError(t, err)
			chain := newPreAuthorizedChain(t, request, root)
			method, _, _ := accessKeyClient(t, chain, "")
			credential, err := method.CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			keychainSignature := common.FromHex(credential.Payload["signature"].(string))
			require.Equal(t, byte(temposigner.SignatureTypeKeychainV2), keychainSignature[0])
			credential.Payload["signature"] = hexutil.Encode(tc.wrap(t, keychainSignature))
			if tc.chain != nil {
				tc.chain(chain)
			}

			intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: chain})
			require.NoError(t, err)
			_, err = intent.Verify(ctx, credential, request.Map())

			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
			var paymentErr *mpp.PaymentError
			require.ErrorAs(t, err, &paymentErr)
		})
	}
}

func TestIsRegistrableKeyAuthorization(t *testing.T) {
	account := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	key := common.HexToAddress("0x00000000000000000000000000000000000000bb")
	token := common.HexToAddress("0x20c0000000000000000000000000000000000001")
	transfer := [4]byte{0xa9, 0x05, 0x9c, 0xbb}
	other := common.HexToAddress("0x00000000000000000000000000000000000000cc")
	base := func() *keychain.KeyAuthorization {
		return keychain.NewKeyAuthorization(42431, keychain.SignatureTypeSecp256k1, key)
	}
	tooLarge := new(big.Int).Lsh(big.NewInt(1), 128)
	manyRules := make([]keychain.SelectorRule, 65)
	for i := range manyRules {
		manyRules[i] = keychain.SelectorRule{Selector: [4]byte{byte(i)}}
	}

	for name, tc := range map[string]struct {
		authorization *keychain.KeyAuthorization
		want          bool
	}{
		"unrestricted":        {base(), true},
		"zero key":            {keychain.NewKeyAuthorization(42431, 0, common.Address{}), false},
		"admin":               {base().IntoAdmin(account), false},
		"same account":        {base().WithAccount(account), true},
		"other account":       {base().WithAccount(other), false},
		"limit":               {base().WithLimits([]keychain.TokenLimit{{Token: token, Amount: big.NewInt(1)}}), true},
		"repeated limit":      {base().WithLimits([]keychain.TokenLimit{{Token: token, Amount: big.NewInt(1)}, {Token: token, Amount: big.NewInt(2)}}), false},
		"limit over 128 bits": {base().WithLimits([]keychain.TokenLimit{{Token: token, Amount: tooLarge}}), false},
		"zero target":         {base().WithAllowedCalls([]keychain.CallScope{{Target: common.Address{}}}), false},
		"repeated target":     {base().WithAllowedCalls([]keychain.CallScope{{Target: token}, {Target: token}}), false},
		"too many rules":      {base().WithAllowedCalls([]keychain.CallScope{{Target: token, SelectorRules: manyRules}}), false},
		"repeated selector": {base().WithAllowedCalls([]keychain.CallScope{{Target: token, SelectorRules: []keychain.SelectorRule{
			{Selector: transfer}, {Selector: transfer},
		}}}), false},
		"recipients on a TIP-20 transfer": {base().WithAllowedCalls([]keychain.CallScope{{Target: token, SelectorRules: []keychain.SelectorRule{
			{Selector: transfer, Recipients: []common.Address{other}},
		}}}), true},
		"recipients on another target": {base().WithAllowedCalls([]keychain.CallScope{{Target: other, SelectorRules: []keychain.SelectorRule{
			{Selector: transfer, Recipients: []common.Address{other}},
		}}}), false},
		"recipients on another selector": {base().WithAllowedCalls([]keychain.CallScope{{Target: token, SelectorRules: []keychain.SelectorRule{
			{Selector: [4]byte{1, 2, 3, 4}, Recipients: []common.Address{other}},
		}}}), false},
		"zero recipient": {base().WithAllowedCalls([]keychain.CallScope{{Target: token, SelectorRules: []keychain.SelectorRule{
			{Selector: transfer, Recipients: []common.Address{{}}},
		}}}), false},
		"repeated recipient": {base().WithAllowedCalls([]keychain.CallScope{{Target: token, SelectorRules: []keychain.SelectorRule{
			{Selector: transfer, Recipients: []common.Address{other, other}},
		}}}), false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, isRegistrableKeyAuthorization(tc.authorization, account))
		})
	}
}

func TestIsPreAuthorizedSignature(t *testing.T) {
	assert.False(t, isPreAuthorizedSignature(preAuthorizedMagic))
	assert.True(t, isPreAuthorizedSignature(append([]byte{0xc0}, preAuthorizedMagic...)))
	assert.False(t, isPreAuthorizedSignature(make([]byte, 65)))
	_, err := unwrapPreAuthorizedSignature(append([]byte{0xc0}, preAuthorizedMagic...))
	assert.Error(t, err)
}
