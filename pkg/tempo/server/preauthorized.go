package chargeserver

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/tempoxyz/tempo-go/pkg/keychain"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// preAuthorizedMagic ends a TIP-1165 pre-authorized signature: 0x1165
// repeated 16 times.
var preAuthorizedMagic = bytes.Repeat([]byte{0x11, 0x65}, 16)

// signatureVerifySelector is the selector of the SignatureVerifier precompile's
// verify(address,bytes32,bytes).
var signatureVerifySelector = crypto.Keccak256([]byte("verify(address,bytes32,bytes)"))[:4]

// Bounds of a key authorization that authorizeKey and the transaction pool
// accept, as viem's isRegistrable checks them.
const (
	preAuthorizedMaxLimits    = 256
	preAuthorizedMaxScopes    = 64
	preAuthorizedMaxGas       = 30_000_000
	preAuthorizedBaseGas      = 21_000
	preAuthorizedKeySlotGas   = 20_000
	preAuthorizedScopeGas     = 5_000
	preAuthorizedTargetGas    = 7_000
	preAuthorizedSelectorGas  = 7_000
	preAuthorizedRecipientGas = 5_000
)

// preAuthorizedTIP20Prefix starts every TIP-20 token address (hex, without 0x).
const preAuthorizedTIP20Prefix = "20c000000000000000000000"

// preAuthorizedMaxLimit is the largest spending limit authorizeKey accepts.
var preAuthorizedMaxLimit = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))

// preAuthorizedConstrainedSelectors are the TIP-20 selectors a selector rule
// with recipients may name: transfer, approve and transferWithMemo.
var preAuthorizedConstrainedSelectors = map[[4]byte]bool{
	{0xa9, 0x05, 0x9c, 0xbb}: true,
	{0x09, 0x5e, 0xa7, 0xb3}: true,
	{0x95, 0x77, 0x7d, 0x59}: true,
}

// isPreAuthorizedSignature reports whether signature ends with the TIP-1165
// pre-authorized signature magic suffix.
func isPreAuthorizedSignature(signature []byte) bool {
	return len(signature) > len(preAuthorizedMagic) &&
		bytes.Equal(signature[len(signature)-len(preAuthorizedMagic):], preAuthorizedMagic)
}

// preAuthorizedSignature is an unwrapped TIP-1165 pre-authorized signature: an
// access key's Keychain V2 signature and the root key's signed authorization
// of that access key.
type preAuthorizedSignature struct {
	keychain      []byte
	authorization *keychain.KeyAuthorization
	rootSignature []byte
}

// unwrapPreAuthorizedSignature decodes
// rlp([keychainSignature, [authorization, rootSignature]]) || magic strictly,
// as ox's SignaturePreAuthorized.unwrap: one list of exactly two items with
// no trailing bytes, a Keychain V2 signature with a primitive inner
// signature, and a signed key authorization that encodes back to the same
// bytes.
func unwrapPreAuthorizedSignature(signature []byte) (*preAuthorizedSignature, error) {
	if !isPreAuthorizedSignature(signature) {
		return nil, errors.New("missing pre-authorized signature suffix")
	}
	body := signature[:len(signature)-len(preAuthorizedMagic)]
	var decoded interface{}
	if err := rlp.DecodeBytes(body, &decoded); err != nil {
		return nil, err
	}
	items, ok := decoded.([]interface{})
	if !ok || len(items) != 2 {
		return nil, errors.New("expected an RLP list of exactly two items")
	}
	keychainSignature, ok := items[0].([]byte)
	if !ok {
		return nil, errors.New("keychain signature is not an RLP string")
	}
	if len(keychainSignature) <= 21 || keychainSignature[0] != temposigner.SignatureTypeKeychainV2 {
		return nil, errors.New("expected a keychain V2 signature")
	}
	if err := temposigner.ValidatePrimitive(keychainSignature[21:]); err != nil {
		return nil, err
	}
	signed, ok := items[1].([]interface{})
	if !ok || len(signed) != 2 {
		return nil, errors.New("key authorization is not signed")
	}
	authorization, rootSignature, err := keychain.DecodeKeyAuthorization(signed)
	if err != nil {
		return nil, err
	}
	rebuilt, err := authorization.BuildSigned(rootSignature)
	if err != nil {
		return nil, err
	}
	encoded, err := rlp.EncodeToBytes([]interface{}{keychainSignature, rebuilt})
	if err != nil || !bytes.Equal(encoded, body) {
		return nil, errors.New("pre-authorized signature is not canonical")
	}
	return &preAuthorizedSignature{
		keychain:      keychainSignature,
		authorization: authorization,
		rootSignature: rootSignature,
	}, nil
}

// verifyPreAuthorizedProof verifies a TIP-1165 pre-authorized proof
// signature over hash for account, as viem's verifyHash does in
// allowAccessKey mode: the access key is registered and active, or the
// bundled key authorization, signed by the account's active root key for
// chainID, would still register it (unexpired, never registered or revoked,
// witness unburned). It returns false for any signature that fails to
// verify, including a reverted read, and an error only when a read fails.
func verifyPreAuthorizedProof(
	ctx context.Context,
	rpc tempo.RPCClient,
	chainID int64,
	account common.Address,
	hash common.Hash,
	signature []byte,
) (bool, error) {
	unwrapped, err := unwrapPreAuthorizedSignature(signature)
	if err != nil {
		return false, nil
	}
	// The inner signature signs keccak256(0x04 || hash || account).
	recovered, err := temposigner.RecoverEnvelope(hash, unwrapped.keychain)
	if err != nil || recovered.Keychain != temposigner.SignatureTypeKeychainV2 || recovered.Account != account {
		return false, nil
	}

	// Registered path: an active registered access key verifies without the
	// authorization.
	key, err := readAccessKey(ctx, rpc, account, recovered.KeyID)
	if err != nil {
		return false, err
	}
	if key != nil && key.active(recovered.KeyID) {
		return true, nil
	}

	authorization := unwrapped.authorization
	if recovered.KeyType != authorization.KeyType || recovered.KeyID != authorization.KeyID {
		return false, nil
	}
	if !isRegistrableKeyAuthorization(authorization, account) {
		return false, nil
	}
	if chainID < 0 || uint64(chainID) != authorization.ChainID {
		return false, nil
	}
	// The access key was never registered and never revoked.
	if key == nil || key.keyID != (common.Address{}) || key.revoked {
		return false, nil
	}
	if authorization.Expiry != 0 {
		timestamp, err := latestBlockTimestamp(ctx, rpc)
		if err != nil {
			return false, err
		}
		if authorization.Expiry <= timestamp {
			return false, nil
		}
	}

	digest, err := authorization.SignatureHash()
	if err != nil {
		return false, nil
	}
	isAdminRoot, err := keychain.IsAdminKey(account, account)
	if err != nil {
		return false, nil
	}
	// authorizeKey refuses a retired root key as an access key.
	isAdminKey, err := keychain.IsAdminKey(authorization.KeyID, authorization.KeyID)
	if err != nil {
		return false, nil
	}
	reads := []struct {
		to   common.Address
		data []byte
		want bool
	}{
		{keychain.GetSignatureVerifierAddress(), signatureVerifyCalldata(account, digest, unwrapped.rootSignature), true},
		// A configuration commitment retires the account's root key.
		{isAdminRoot.To, isAdminRoot.Data, true},
		{isAdminKey.To, isAdminKey.Data, true},
	}
	if authorization.Witness != nil {
		reads = append(reads, struct {
			to   common.Address
			data []byte
			want bool
		}{
			keychain.GetKeychainAddress(),
			common.FromHex(keychain.EncodeIsKeyAuthorizationWitnessBurnedCalldata(account, *authorization.Witness)),
			false,
		})
	}
	for _, read := range reads {
		value, ok, err := callBool(ctx, rpc, read.to, read.data)
		if err != nil {
			return false, err
		}
		if !ok || value != read.want {
			return false, nil
		}
	}
	return true, nil
}

// isRegistrableKeyAuthorization reports whether authorization passes the
// checks of authorizeKey and the transaction pool that need no chain state,
// as viem's isRegistrable.
func isRegistrableKeyAuthorization(authorization *keychain.KeyAuthorization, account common.Address) bool {
	if authorization.KeyID == (common.Address{}) || authorization.IsAdmin {
		return false
	}
	if authorization.Account != nil && *authorization.Account != account {
		return false
	}
	if authorization.Limits != nil {
		limits := *authorization.Limits
		if len(limits) > preAuthorizedMaxLimits {
			return false
		}
		tokens := make(map[common.Address]bool, len(limits))
		for _, limit := range limits {
			if tokens[limit.Token] || limit.Amount == nil || limit.Amount.Cmp(preAuthorizedMaxLimit) > 0 {
				return false
			}
			tokens[limit.Token] = true
		}
	}
	var scopes []keychain.CallScope
	if authorization.AllowedCalls != nil {
		scopes = *authorization.AllowedCalls
	}
	if len(scopes) > preAuthorizedMaxScopes {
		return false
	}
	targets := make(map[common.Address]bool, len(scopes))
	selectorCount, recipientCount := 0, 0
	for _, scope := range scopes {
		// Strict decoding (ox) rejects a repeated target.
		if scope.Target == (common.Address{}) || targets[scope.Target] || len(scope.SelectorRules) > preAuthorizedMaxScopes {
			return false
		}
		targets[scope.Target] = true
		selectors := make(map[[4]byte]bool, len(scope.SelectorRules))
		for _, rule := range scope.SelectorRules {
			if selectors[rule.Selector] {
				return false
			}
			selectors[rule.Selector] = true
			if len(rule.Recipients) == 0 {
				continue
			}
			if len(rule.Recipients) > preAuthorizedMaxScopes ||
				!strings.HasPrefix(hex.EncodeToString(scope.Target.Bytes()), preAuthorizedTIP20Prefix) ||
				!preAuthorizedConstrainedSelectors[rule.Selector] {
				return false
			}
			recipients := make(map[common.Address]bool, len(rule.Recipients))
			for _, recipient := range rule.Recipients {
				if recipient == (common.Address{}) || recipients[recipient] {
					return false
				}
				recipients[recipient] = true
			}
			recipientCount += len(rule.Recipients)
		}
		selectorCount += len(scope.SelectorRules)
	}
	// The call scope surcharge alone can exceed the transaction gas limit
	// cap, so no transaction could carry the authorization.
	gas := preAuthorizedBaseGas + preAuthorizedKeySlotGas + preAuthorizedScopeGas +
		preAuthorizedTargetGas*len(targets) +
		preAuthorizedSelectorGas*selectorCount +
		preAuthorizedRecipientGas*recipientCount
	return gas <= preAuthorizedMaxGas
}

// accessKeyInfo is the AccountKeychain's record of an access key (getKey).
type accessKeyInfo struct {
	keyID   common.Address
	expiry  *big.Int
	revoked bool
}

// active reports whether the keychain stores accessKey under its own,
// non-zero key ID. As mppx (Actions.accessKey.getMetadata), a key is active
// while it is not revoked and its expiry is in the future, so a stored expiry
// of 0 (an unknown key) is inactive.
func (k *accessKeyInfo) active(accessKey common.Address) bool {
	return k.keyID != (common.Address{}) && k.keyID == accessKey &&
		k.expiry.Cmp(big.NewInt(time.Now().Unix())) > 0 && !k.revoked
}

// readAccessKey reads AccountKeychain.getKey(account, accessKey). It returns
// nil for a reverted or malformed read, and an error when the read fails.
func readAccessKey(ctx context.Context, rpc tempo.RPCClient, account, accessKey common.Address) (*accessKeyInfo, error) {
	result, ok, err := ethCall(ctx, rpc, keychain.GetKeychainAddress(),
		common.FromHex(keychain.GetKeySelector+addressToWord(account)+addressToWord(accessKey)))
	if err != nil || !ok {
		return nil, err
	}
	key, err := parseAccessKeyInfo(result)
	if err != nil {
		return nil, nil
	}
	return key, nil
}

func parseAccessKeyInfo(result []byte) (*accessKeyInfo, error) {
	if len(result) < 160 {
		return nil, fmt.Errorf("getKey result too short")
	}
	revoked := false
	for _, value := range result[128:160] {
		if value != 0 {
			revoked = true
		}
	}
	return &accessKeyInfo{
		keyID:   common.BytesToAddress(result[44:64]),
		expiry:  new(big.Int).SetBytes(result[64:96]),
		revoked: revoked,
	}, nil
}

// callBool runs an eth_call returning an ABI bool. ok is false for a
// reverted or malformed read; err is set only when the read fails.
func callBool(ctx context.Context, rpc tempo.RPCClient, to common.Address, data []byte) (value, ok bool, err error) {
	result, ok, err := ethCall(ctx, rpc, to, data)
	if err != nil || !ok {
		return false, false, err
	}
	value, err = keychain.ParseBoolResult(result)
	if err != nil {
		return false, false, nil
	}
	return value, true, nil
}

// ethCall runs an eth_call at the latest block. ok is false when the node
// answers with an error (a revert); err is set when the request fails.
func ethCall(ctx context.Context, rpc tempo.RPCClient, to common.Address, data []byte) (result []byte, ok bool, err error) {
	response, err := rpc.SendRequest(ctx, "eth_call", map[string]any{
		"to":   to.Hex(),
		"data": hexutil.Encode(data),
	}, "latest")
	if err != nil {
		return nil, false, err
	}
	if response.CheckError() != nil {
		return nil, false, nil
	}
	encoded, isString := response.Result.(string)
	if !isString {
		return nil, false, nil
	}
	result, err = hexutil.Decode(encoded)
	if err != nil {
		return nil, false, nil
	}
	return result, true, nil
}

// latestBlockTimestamp reads the latest block's timestamp.
func latestBlockTimestamp(ctx context.Context, rpc tempo.RPCClient) (uint64, error) {
	response, err := rpc.SendRequest(ctx, "eth_getBlockByNumber", "latest", false)
	if err != nil {
		return 0, err
	}
	if err := response.CheckError(); err != nil {
		return 0, err
	}
	block, _ := response.Result.(map[string]any)
	return hexutil.DecodeUint64(asString(block["timestamp"]))
}

// signatureVerifyCalldata encodes SignatureVerifier
// verify(address signer, bytes32 hash, bytes signature).
func signatureVerifyCalldata(signer common.Address, hash common.Hash, signature []byte) []byte {
	data := make([]byte, 0, 4+32*4+len(signature)+31)
	data = append(data, signatureVerifySelector...)
	data = append(data, common.LeftPadBytes(signer.Bytes(), 32)...)
	data = append(data, hash.Bytes()...)
	data = append(data, common.LeftPadBytes(big.NewInt(96).Bytes(), 32)...)
	data = append(data, common.LeftPadBytes(big.NewInt(int64(len(signature))).Bytes(), 32)...)
	data = append(data, signature...)
	if padding := len(signature) % 32; padding != 0 {
		data = append(data, make([]byte, 32-padding)...)
	}
	return data
}
