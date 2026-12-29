package chargeserver

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/tempoxyz/tempo-go/pkg/keychain"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/zone"
)

// validateCredential checks credential against requestMap. simulate is
// whether to simulate a transaction the payer funds itself: only Broadcast,
// whose confirmed receipt gates settlement, may skip it.
func (i *Intent) validateCredential(
	ctx context.Context,
	credential *mpp.Credential,
	requestMap map[string]any,
	simulate bool,
) (*validatedChargeCredential, error) {
	if credential == nil {
		return nil, mpp.ErrMalformedCredential("credential is required")
	}
	if !hasReplayStore(i.store) {
		return nil, fmt.Errorf("tempo server: configure a shared persistent replay Store before verifying payments; MemoryStore is only suitable for single-process development")
	}
	request, err := tempo.ParseChargeRequest(requestMap)
	if err != nil {
		return nil, mpp.ErrBadRequest(err.Error())
	}
	payload, err := tempo.ParseChargeCredentialPayload(credential.Payload)
	if err != nil {
		return nil, mpp.ErrInvalidPayload(err.Error())
	}
	// Nothing binds a zone credential's source to the withdrawal, which pays
	// from a Zone sender the server cannot see, so a source on one could name
	// any account as the payer. Zone clients send none (mppx reports
	// payer: undefined for zone credentials), so refuse one that does.
	if payload.Type == tempo.CredentialTypeZone && credential.Source != "" {
		return nil, mpp.ErrInvalidPayload("zone credentials must not carry a source")
	}
	source, err := parseSourceDID(credential.Source)
	if err != nil {
		return nil, mpp.ErrInvalidPayload("credential source is invalid")
	}
	if source != nil && request.MethodDetails.ChainID != nil && source.chainID != *request.MethodDetails.ChainID {
		return nil, mpp.ErrInvalidPayload("credential source chain id does not match the challenge")
	}
	// As in mppx, a zero-amount charge is paid only with a proof, sponsored
	// or not; a sponsored charge accepts a push (hash) credential, which the
	// client broadcast and paid fees for itself.
	if request.IsZeroAmount() && payload.Type != tempo.CredentialTypeProof {
		return nil, mpp.ErrInvalidPayload("zero-amount challenges require a proof credential")
	}
	if !request.Allows(payload.Type) {
		if payload.Type == tempo.CredentialTypeZone {
			return nil, mpp.ErrVerificationFailed("zone credentials are not supported for this challenge")
		}
		return nil, mpp.ErrInvalidPayload(fmt.Sprintf("credential type %q is not allowed for this challenge", payload.Type))
	}
	// Push (hash, zone) and proof credentials are bound only to the challenge
	// ID. Without a per-issuance nonce every requester of the route holds that
	// ID and could redeem someone else's payment, so, as in mppx, only pull
	// (transaction) credentials are accepted for such a challenge.
	if payload.Type != tempo.CredentialTypeTransaction && !hasChallengeNonce(credential.Challenge) {
		return nil, mpp.ErrInvalidChallenge(credential.Challenge.ID, fmt.Sprintf("%s credentials need a challenge with a nonce", payload.Type))
	}
	if payload.Type == tempo.CredentialTypeZone {
		// Check what the challenge allows before any RPC, as mppx does.
		if !tempo.ZoneAccepted(request.MethodDetails.Zones, payload.ZoneID) {
			return nil, mpp.ErrVerificationFailed(fmt.Sprintf("zone is not accepted for this challenge (zoneId %d)", payload.ZoneID))
		}
		if len(request.MethodDetails.Splits) > 0 {
			return nil, mpp.ErrVerificationFailed("zone credentials do not support split payments")
		}
	}

	rpc, err := i.resolveRPC(request)
	if err != nil {
		return nil, err
	}

	validated := &validatedChargeCredential{
		payload: payload,
		request: request,
		rpc:     rpc,
		source:  source,
	}
	switch payload.Type {
	case tempo.CredentialTypeHash:
		if err := i.validateHash(ctx, credential, validated); err != nil {
			return nil, err
		}
	case tempo.CredentialTypeProof:
		if err := i.validateProof(ctx, credential, validated); err != nil {
			return nil, err
		}
	case tempo.CredentialTypeTransaction:
		if err := i.validateTransaction(ctx, credential, validated, simulate); err != nil {
			return nil, err
		}
	case tempo.CredentialTypeZone:
		if err := i.validateZone(ctx, credential, validated); err != nil {
			return nil, err
		}
	default:
		return nil, mpp.ErrInvalidPayload(fmt.Sprintf("unsupported credential type %q", payload.Type))
	}
	return validated, nil
}

func (i *Intent) validateHash(
	ctx context.Context,
	credential *mpp.Credential,
	validated *validatedChargeCredential,
) error {
	request := validated.request
	source := validated.source
	// A configured memo is shared by every payer on the route, so it cannot
	// tie an unsigned hash to this challenge: servers never offer push mode
	// with methodDetails.memo, and refuse hash credentials for it.
	if request.MethodDetails.Memo != "" {
		return mpp.ErrVerificationFailed("hash credentials are not accepted when methodDetails.memo is set")
	}
	// A sponsored charge is paid only with a transaction the fee payer
	// co-signs (req-tempo-charge-031): a hash names a transaction the client
	// broadcast and paid fees for itself.
	if request.MethodDetails.FeePayer {
		return mpp.ErrVerificationFailed("hash credentials are not accepted when methodDetails.feePayer is true")
	}
	if source == nil {
		return mpp.ErrInvalidPayload("hash credential must include a source")
	}
	// A challenge without a chainId is bound to the chain the RPC serves, as
	// in mppx.
	chainID, err := resolveChallengeChainID(ctx, validated.rpc, request)
	if err != nil {
		return err
	}
	if source.chainID != chainID {
		return mpp.ErrInvalidPayload("credential source chain id does not match the challenge")
	}
	// Replays are answered before the receipt lookup; Broadcast still claims
	// the hash atomically.
	if err := i.rejectUsedCredential(ctx, tempo.ChargeStoreKey(validated.payload.Hash), "transaction hash already used"); err != nil {
		return err
	}
	// Refuse a credential past its grace before any RPC.
	if err := validateChallengeExpiry(credential, i.ExpiryGrace(credential)); err != nil {
		return err
	}
	receiptMap, err := fetchReceipt(ctx, validated.rpc, validated.payload.Hash)
	if err != nil {
		return err
	}
	// A Zone portal's settlement transaction settles many withdrawals, each
	// paid for by its own zone credential, whose replay key is the sender
	// tag. Redeeming it as a hash credential too would pay twice for one
	// withdrawal, so a receipt with a WithdrawalProcessed event, from any
	// address, is refused, as in mpp-rs.
	if hasZoneSettlementLog(receiptMap) {
		return mpp.ErrVerificationFailed("zone settlement transactions can't be redeemed as hash credentials; use a zone credential")
	}
	transfers, ok := receiptTransfers(receiptMap, request, source.address)
	if !ok {
		return mpp.ErrVerificationFailed("transaction receipt does not satisfy the charge request")
	}
	// Built once per verification: it hashes the realm and challenge ID.
	binding := newMemoBinding(credential.Challenge.Realm, credential.Challenge.ID)
	matched, skipped, err := matchPushTransfers(transfers, expectedPushTransfers(request), binding)
	if err != nil {
		return err
	}
	// A counted transfer without this challenge's attribution memo (a plain
	// split, or one carrying its configured memo) isn't tied to it, so
	// another challenge paid in the same transaction could count it again
	// once this hash's replay key expires. Count such a transfer only when
	// the source's transfers pay no other challenge. Other senders'
	// transfers don't matter: a hash credential counts only its own source's.
	if skipped {
		for _, transfer := range matched {
			if !transfer.hasMemo || !binding.bound(transfer.memo) {
				return errMemoNotBound()
			}
		}
	}
	// A credential presented after its challenge expired is accepted only for
	// a transaction mined before then; see IntentConfig.CredentialGrace.
	if err := validateSettledBeforeExpiry(ctx, validated.rpc, credential, receiptMap, i.clock()); err != nil {
		return err
	}
	// The primary transfer carries this challenge's attribution memo.
	validated.challengeBound = true
	validated.sender = common.HexToAddress(source.address)
	return nil
}

// hasZoneSettlementLog reports whether a receipt has a log whose first topic
// is the Zone portal WithdrawalProcessed event signature.
func hasZoneSettlementLog(receipt map[string]any) bool {
	logs, _ := receipt["logs"].([]any)
	for _, rawLog := range logs {
		entry, ok := rawLog.(map[string]any)
		if !ok {
			continue
		}
		topics, ok := entry["topics"].([]any)
		if ok && len(topics) > 0 && strings.EqualFold(asString(topics[0]), zone.ProcessedTopic.Hex()) {
			return true
		}
	}
	return false
}

// validateZone verifies a payment that a Zone withdrawal settled on Tempo,
// as mppx's validateZoneCredential: the Zone's portal emitted
// WithdrawalProcessed for the sender tag in the settlement transaction, the
// payout succeeded, and the withdrawal in that transaction's
// processWithdrawals calldata pays the request's amount of its currency to its
// recipient, without a callback, with a memo bound to this challenge. The
// event carries no memo, so the calldata shows what was paid and for which
// challenge. validateCredential has already checked the Zone and mode.
func (i *Intent) validateZone(
	ctx context.Context,
	credential *mpp.Credential,
	validated *validatedChargeCredential,
) error {
	request := validated.request
	payload := validated.payload
	portal := zone.PortalAddress(payload.ZoneID)
	senderTag := common.HexToHash(payload.SenderTag)
	// Refuse a credential past its grace before any RPC.
	if err := validateChallengeExpiry(credential, i.ExpiryGrace(credential)); err != nil {
		return err
	}
	receipt, err := fetchReceipt(ctx, validated.rpc, payload.Hash)
	if err != nil {
		if isTransactionReverted(err) {
			return mpp.ErrVerificationFailed("settlement transaction reverted")
		}
		// fetchReceipt passes a JSON-RPC error's text on; keep the upstream
		// node's message out of the client's problem response.
		return mpp.ErrVerificationFailed("failed to fetch settlement receipt")
	}
	event, ok := zone.FindProcessedEvent(receipt, portal, senderTag)
	if !ok {
		return mpp.ErrVerificationFailed("zone withdrawal not settled")
	}
	if !event.CallbackSuccess {
		return mpp.ErrVerificationFailed("zone withdrawal bounced")
	}
	response, err := validated.rpc.SendRequest(ctx, "eth_getTransactionByHash", payload.Hash)
	if err != nil {
		return mpp.ErrVerificationFailed("failed to fetch settlement transaction")
	}
	if err := response.CheckError(); err != nil {
		return mpp.ErrVerificationFailed("failed to fetch settlement transaction")
	}
	transaction, _ := response.Result.(map[string]any)
	var calls []any
	if rawCalls, ok := transaction["calls"].([]any); ok {
		calls = rawCalls
	} else if to := asString(transaction["to"]); to != "" {
		calls = []any{map[string]any{"to": to, "input": transaction["input"]}}
	}
	withdrawal, ok := zone.FindWithdrawal(calls, portal, senderTag)
	terms, termsErr := request.Terms()
	if !ok || termsErr != nil ||
		withdrawal.GasLimit != 0 ||
		withdrawal.To != terms.Recipient.Common() ||
		withdrawal.Token != terms.Currency.Common() ||
		withdrawal.Amount == nil || withdrawal.Amount.Cmp(terms.Amount.Atomic()) != 0 {
		return mpp.ErrVerificationFailed("zone withdrawal not found")
	}
	memo := hexutil.Encode(withdrawal.Memo[:])
	if !tempo.VerifyAttributionServer(memo, credential.Challenge.Realm) || !tempo.VerifyAttributionChallenge(memo, credential.Challenge.ID) {
		// As in mppx, a push payment without this challenge's attribution memo
		// fails verification.
		return mpp.ErrVerificationFailed("memo is not bound to this challenge")
	}
	// The withdrawal's attribution memo names this challenge, so no other
	// challenge accepts it and its replay key may expire with the challenge.
	validated.challengeBound = true
	// A credential presented after its challenge expired is accepted only for
	// a withdrawal that settled before then; see
	// IntentConfig.CredentialGrace.
	return validateSettledBeforeExpiry(ctx, validated.rpc, credential, receipt, i.clock())
}

// validateSettledBeforeExpiry rejects a hash or zone credential presented
// after its challenge expired unless the block of its transaction's receipt
// was produced before the expiry. A credential presented before the expiry
// needs no lookup.
func validateSettledBeforeExpiry(ctx context.Context, rpc tempo.RPCClient, credential *mpp.Credential, receipt map[string]any, now time.Time) error {
	expiresValue := credential.Challenge.Expires
	expires, err := parseExpires(expiresValue)
	if err != nil || now.Before(expires) {
		return nil
	}
	blockNumber := asString(receipt["blockNumber"])
	if blockNumber == "" {
		return mpp.ErrVerificationFailed("failed to fetch settlement block")
	}
	response, err := rpc.SendRequest(ctx, "eth_getBlockByNumber", blockNumber, false)
	if err != nil {
		return mpp.ErrVerificationFailed("failed to fetch settlement block")
	}
	if err := response.CheckError(); err != nil {
		return mpp.ErrVerificationFailed("failed to fetch settlement block")
	}
	block, _ := response.Result.(map[string]any)
	timestamp, err := hexutil.DecodeUint64(asString(block["timestamp"]))
	if err != nil || timestamp > math.MaxInt64 {
		return mpp.ErrVerificationFailed("failed to fetch settlement block")
	}
	if !time.Unix(int64(timestamp), 0).Before(expires) {
		return mpp.ErrPaymentExpired(expiresValue)
	}
	return nil
}

func (i *Intent) validateProof(
	ctx context.Context,
	credential *mpp.Credential,
	validated *validatedChargeCredential,
) error {
	request := validated.request
	source := validated.source
	if !request.IsZeroAmount() {
		return mpp.ErrInvalidPayload("proof credentials are only valid for zero-amount challenges")
	}
	// Replays are answered before the signature is verified, as the
	// specification orders it; Broadcast still claims the proof atomically.
	if err := i.rejectUsedCredential(ctx, tempo.ChargeProofStoreKey(credential.Challenge.ID), "proof credential already used"); err != nil {
		return err
	}
	if source == nil {
		return mpp.ErrInvalidPayload("proof credential must include a source")
	}
	chainID, err := resolveChallengeChainID(ctx, validated.rpc, request)
	if err != nil {
		return err
	}
	if source.chainID != chainID {
		return mpp.ErrInvalidPayload("credential source chain id does not match the challenge")
	}
	// Bind the digest to the claimed payer so a proof cannot be replayed
	// against a different account (e.g. via a shared access key).
	proofHash, err := tempo.ProofTypedDataHash(chainID, common.HexToAddress(source.address), credential.Challenge.ID, credential.Challenge.Realm)
	if err != nil {
		return mpp.ErrVerificationFailed("failed to construct proof payload")
	}
	// A TIP-1165 pre-authorized signature bundles the root key's
	// authorization of an access key the chain may not have registered yet,
	// as mppx verifies it (viem's verifyHash in allowAccessKey mode).
	if raw, err := hexutil.Decode(validated.payload.Signature); err == nil && isPreAuthorizedSignature(raw) {
		valid, err := verifyPreAuthorizedProof(ctx, validated.rpc, chainID, common.HexToAddress(source.address), proofHash, raw)
		if err != nil {
			return mpp.ErrVerificationFailed("failed to verify proof signature")
		}
		if !valid {
			return mpp.ErrInvalidPayload("proof signature does not match source")
		}
		validated.challengeBound = true
		validated.sender = common.HexToAddress(source.address)
		return nil
	}
	proofSigner, err := recoverProofSigner(proofHash, validated.payload.Signature, common.HexToAddress(source.address))
	if err != nil {
		return mpp.ErrInvalidPayload("proof signature is invalid")
	}
	if strings.EqualFold(proofSigner.Hex(), source.address) {
		// As mppx: the source's own key counts only while the account has no
		// TIP-1107 config commitment, since registering a config retires the
		// root key. A failed read is never taken to be zero, and is reported
		// as a failed read rather than as a bad signature.
		retired, err := hasConfigCommitment(ctx, validated.rpc, proofSigner)
		if err != nil {
			return mpp.ErrVerificationFailed("failed to fetch config commitment")
		}
		if retired {
			return mpp.ErrInvalidPayload("proof signature does not match source")
		}
	} else {
		active, err := isActiveAccessKey(ctx, validated.rpc, common.HexToAddress(source.address), proofSigner)
		if err != nil || !active {
			return mpp.ErrInvalidPayload("proof signature does not match source")
		}
	}
	// A proof's replay key is its challenge ID.
	validated.challengeBound = true
	validated.sender = common.HexToAddress(source.address)
	return nil
}

func (i *Intent) validateTransaction(
	ctx context.Context,
	credential *mpp.Credential,
	validated *validatedChargeCredential,
	simulate bool,
) error {
	request := validated.request
	tx, feePayerForm, err := deserializeTransactionCredential(validated.payload.Signature)
	if err != nil {
		return mpp.ErrInvalidPayload("failed to deserialize transaction payload")
	}
	transfers, ok := transactionTransfers(tx, request)
	if !ok || !matchTransfers(transfers, expectedTransactionTransfers(request, credential.Challenge.Digest), credential.Challenge.Realm, credential.Challenge.ID) {
		return mpp.ErrInvalidPayload("transaction does not contain a matching Tempo transfer")
	}
	validated.challengeBound = boundToChallenge(transfers, credential.Challenge.Realm, credential.Challenge.ID)

	sender, err := verifyTransactionSender(tx)
	if err != nil {
		return mpp.ErrInvalidPayload("transaction signature is invalid")
	}
	if validated.source != nil {
		// A challenge without a chainId is bound to the chain the RPC serves.
		chainID, err := resolveChallengeChainID(ctx, validated.rpc, request)
		if err != nil {
			return err
		}
		if validated.source.chainID != chainID {
			return mpp.ErrInvalidPayload("credential source chain id does not match the challenge")
		}
		if !strings.EqualFold(validated.source.address, sender.Hex()) {
			return mpp.ErrInvalidPayload("credential source does not match transaction signer")
		}
	}
	tx.From = sender

	if request.MethodDetails.FeePayer {
		// Answer a sponsored transaction that already settled as a replay
		// before the fee token and sponsor policy checks, which may have
		// changed since it settled, as mppx claims its hash before applying
		// the fee payer policy: a lost response then still recovers its
		// Receipt. Broadcast still claims the hash atomically.
		clientTxHash, err := sponsoredTransactionHash(tx, sender)
		if err != nil {
			return mpp.ErrMalformedCredential("failed to hash fee payer transaction")
		}
		if err := i.rejectUsedCredential(ctx, tempo.ChargeSponsoredTransactionStoreKey(clientTxHash), "sponsored transaction already used"); err != nil {
			return err
		}
		// Unless it already settled (answered above as a replay) or this
		// server already broadcast it for this challenge, whose outcome was
		// unknown and which broadcastTransaction recovers under the rules it
		// was first sent with, its memo must name the challenge now.
		if serverMemoUnbound(request, credential.Challenge.Digest, credential.Challenge.Realm, credential.Challenge.ID) {
			own, err := i.isOwnSponsoredBroadcast(ctx, clientTxHash, credential.Challenge.ID)
			if err != nil {
				return err
			}
			if !own {
				return errMemoNotBound()
			}
		}
		var policy FeePayerPolicy
		if i.usesHostedFeePayer() {
			// A hosted fee payer picks the fee token; only an explicit
			// AllowedFeeTokens list restricts it, as in mppx.
			if feePayerForm && tx.FeeToken != (common.Address{}) && i.feeTokens != nil && !slices.Contains(i.feeTokens, tx.FeeToken) {
				return mpp.ErrInvalidPayload("fee payer transaction fee token is not supported")
			}
			policy, err = i.sponsorPolicyFor(tx.FeeToken)
			if err != nil {
				return err
			}
		} else {
			allowed, err := i.allowedFeeTokens(ctx, validated.rpc, request)
			if err != nil {
				return err
			}
			if feePayerForm && tx.FeeToken != (common.Address{}) && !slices.Contains(allowed, tx.FeeToken) {
				return mpp.ErrInvalidPayload("fee payer transaction fee token is not supported")
			}
			feeToken := allowed[0]
			if tx.FeeToken != (common.Address{}) {
				feeToken = tx.FeeToken
			}
			if i.feePayerSigner != nil {
				feeToken, err = i.resolveFeeToken(ctx, validated.rpc, allowed, func(token common.Address) *big.Int {
					// Size each token's budget by its own sponsor policy, as
					// the preflight does.
					policy, err := i.sponsorPolicyFor(token)
					if err != nil {
						policy = defaultFeePayerPolicy()
					}
					return feePayerGasBudget(tx, policy)
				})
				if err != nil {
					return err
				}
				validated.feeToken = feeToken
				if i.feeToken == (common.Address{}) {
					for _, token := range allowed {
						if token != feeToken {
							validated.altFeeTokens = append(validated.altFeeTokens, token)
						}
					}
				}
			}
			policy, err = i.feePayerPolicyFor(feeToken.Hex())
			if err != nil {
				return err
			}
		}
		// tempo-go exposes the signing primitives already; this package keeps the
		// sponsor policy checks local until a shared helper exists upstream.
		if err := validateFeePayerTransaction(tx, credential.Challenge.Expires, policy); err != nil {
			return mpp.WithPaymentStage(err, stageAssertTransactionPolicy)
		}
		if !tx.AwaitingFeePayer {
			return mpp.ErrInvalidPayload("fee payer transaction must be marked as awaiting a fee payer")
		}
		if tx.NonceKey == nil || tx.NonceKey.Cmp(tempo.ExpiringNonceKey) != 0 {
			return mpp.ErrInvalidPayload("fee payer transaction must use the expiring nonce key")
		}
		if !feePayerForm && tx.FeeToken != (common.Address{}) {
			return mpp.ErrInvalidPayload("fee payer transaction must omit fee token before co-signing")
		}
	} else {
		// Answer replays before the state-dependent simulation: once the first
		// payment has moved funds, a replayed simulation can fail and would
		// otherwise send a fresh 402 challenge. Broadcast still claims the hash
		// atomically.
		serialized, err := tempotx.Serialize(tx, nil)
		if err != nil {
			return mpp.ErrVerificationFailed("failed to serialize transaction")
		}
		// Hash the canonical envelope that broadcast claims, so the replay
		// key matches.
		serialized, err = canonicalBroadcastTransaction(serialized)
		if err != nil {
			return mpp.ErrVerificationFailed("failed to serialize transaction")
		}
		hash, err := tempotx.ComputeHash(serialized)
		if err != nil {
			return mpp.ErrVerificationFailed("failed to compute transaction hash")
		}
		if err := i.rejectUsedCredential(ctx, tempo.ChargeStoreKey(hash.Hex()), "transaction hash already used"); err != nil {
			if mpp.ErrorCode(err) == "credential_replayed" {
				return i.transactionReplayError(ctx, validated.rpc, hash.Hex(), credential.Challenge.ID)
			}
			return err
		}
		// A transaction already on chain pays only when this server
		// broadcast it for this challenge (see rejectIncludedTransaction).
		// Answer it as a replay before the memo check and the simulation,
		// which would fail on its spent nonce with a less useful error, and
		// skip both for a transaction Broadcast recovers from its receipt.
		included, err := i.rejectIncludedTransaction(ctx, validated.rpc, hash.Hex(), credential.Challenge.ID)
		if err != nil {
			return err
		}
		// Anyone holding the client's signed transaction can submit it, so
		// only this challenge's attribution memo ties its settlement to this
		// challenge: an unsponsored transaction must carry it on some
		// transfer, as in mppx. A route with a methodDetails.memo, which
		// clients pay on the primary transfer in its place, keeps the check
		// in broadcastTransaction that refuses a transaction someone else
		// submitted first. A transaction this server already broadcast for
		// this challenge, whose outcome was unknown, is recovered under the
		// rules it was first sent with. A methodDetails.memo on a challenge
		// with a body digest must be that attribution memo itself.
		unbound := !validated.challengeBound && request.MethodDetails.Memo == ""
		if included == nil && (unbound || serverMemoUnbound(request, credential.Challenge.Digest, credential.Challenge.Realm, credential.Challenge.ID)) {
			own, err := i.isOwnBroadcast(ctx, hash.Hex(), credential.Challenge.ID)
			if err != nil {
				return err
			}
			if !own {
				return errMemoNotBound()
			}
		}
		if included == nil && simulate {
			if err := simulateTransactionExecution(ctx, validated.rpc, tx); err != nil {
				return mpp.WithPaymentStage(err, stageSimulateTempoTransaction)
			}
		}
	}
	validated.sender = sender
	validated.tx = tx
	return nil
}

// rejectUsedCredential reads replay state without claiming it, so replays are
// rejected before any check that depends on chain state or signatures.
// Any value counts as used, as for store.TryClaim, except a replay marker
// whose expiry has passed.
func (i *Intent) rejectUsedCredential(ctx context.Context, key, reason string) error {
	value, exists, err := i.store.Get(ctx, key)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if expiresAt, isMarker := store.MarkerExpiry(value); isMarker && !expiresAt.After(time.Now()) {
		return nil
	}
	return mpp.ErrCredentialReplayed(reason)
}

// validateChallengeExpiry requires credential's challenge to carry a
// well-formed expiry that has not passed, or that passed less than grace ago.
func validateChallengeExpiry(credential *mpp.Credential, grace time.Duration) error {
	if credential == nil {
		return mpp.ErrMalformedCredential("credential is required")
	}
	expiresValue := credential.Challenge.Expires
	if expiresValue == "" {
		return mpp.ErrInvalidChallenge(credential.Challenge.ID, "missing required expires")
	}
	expires, err := parseExpires(expiresValue)
	if err != nil {
		return mpp.ErrInvalidChallenge(credential.Challenge.ID, "invalid expires format")
	}
	if !time.Now().UTC().Before(expires.Add(max(grace, 0))) {
		return mpp.ErrPaymentExpired(expiresValue)
	}
	return nil
}

// recoverProofSigner recovers the key that signed a proof with tempo-go's
// signer.RecoverEnvelope: a secp256k1, P256 or WebAuthn signature over the
// proof digest, or a Keychain envelope naming source whose inner signature
// (any of those) signs the digest (Keychain V1, type 0x03) or
// keccak256(0x04 || digest || source) (Keychain V2, type 0x04), as mppx's
// recoverAuthorizedProofSigner does.
func recoverProofSigner(proofHash common.Hash, encoded string, source common.Address) (common.Address, error) {
	raw, err := hexutil.Decode(encoded)
	if err != nil {
		return common.Address{}, err
	}
	recovered, err := temposigner.RecoverEnvelope(proofHash, raw)
	if err != nil {
		return common.Address{}, err
	}
	if recovered.Keychain != 0 && recovered.Account != source {
		return common.Address{}, fmt.Errorf("keychain proof root mismatch")
	}
	return recovered.KeyID, nil
}

// recoverSecp256k1 recovers the signer of a 65-byte r || s || v signature,
// v being 0, 1, 27 or 28.
func recoverSecp256k1(hash common.Hash, raw []byte) (common.Address, error) {
	if len(raw) != 65 {
		return common.Address{}, fmt.Errorf("unexpected signature length %d", len(raw))
	}
	v := raw[64]
	if v >= 27 {
		v -= 27
	}
	if v > 1 {
		return common.Address{}, fmt.Errorf("invalid recovery id")
	}
	return temposigner.RecoverAddress(hash, temposigner.NewSignature(
		new(big.Int).SetBytes(raw[:32]),
		new(big.Int).SetBytes(raw[32:64]),
		v,
	))
}

func isActiveAccessKey(ctx context.Context, rpc tempo.RPCClient, account, accessKey common.Address) (bool, error) {
	callData := keychain.GetKeySelector + addressToWord(account) + addressToWord(accessKey)
	response, err := rpc.SendRequest(ctx, "eth_call", map[string]any{
		"to":   keychain.GetKeychainAddress().Hex(),
		"data": callData,
	}, "latest")
	if err != nil {
		return false, err
	}
	if err := response.CheckError(); err != nil {
		return false, err
	}
	result, ok := response.Result.(string)
	if !ok {
		return false, fmt.Errorf("unexpected getKey result %T", response.Result)
	}
	resultBytes, err := hex.DecodeString(strings.TrimPrefix(result, "0x"))
	if err != nil {
		return false, err
	}
	key, err := parseAccessKeyInfo(resultBytes)
	if err != nil {
		return false, err
	}
	return key.active(accessKey), nil
}

// configurableAccountAddress is the TIP-1107 configurable account precompile.
var configurableAccountAddress = common.HexToAddress("0xAACC000000000000000000000000000000000000")

// getConfigCommitmentSelector is the function selector for
// getConfigCommitment(address).
var getConfigCommitmentSelector = hexutil.Encode(crypto.Keccak256([]byte("getConfigCommitment(address)"))[:4])

// hasConfigCommitment reports whether account has a nonzero TIP-1107 config
// commitment, which retires its root key. A chain without the precompile
// answers no data: no commitment.
func hasConfigCommitment(ctx context.Context, rpc tempo.RPCClient, account common.Address) (bool, error) {
	response, err := rpc.SendRequest(ctx, "eth_call", map[string]any{
		"to":   configurableAccountAddress.Hex(),
		"data": getConfigCommitmentSelector + addressToWord(account),
	}, "latest")
	if err != nil {
		return false, err
	}
	if err := response.CheckError(); err != nil {
		return false, err
	}
	result, ok := response.Result.(string)
	if !ok {
		return false, fmt.Errorf("unexpected getConfigCommitment result %T", response.Result)
	}
	resultBytes, err := hex.DecodeString(strings.TrimPrefix(result, "0x"))
	if err != nil {
		return false, err
	}
	if len(resultBytes) == 0 {
		return false, nil
	}
	if len(resultBytes) != 32 {
		return false, fmt.Errorf("unexpected getConfigCommitment result length %d", len(resultBytes))
	}
	return common.BytesToHash(resultBytes) != (common.Hash{}), nil
}

func addressToWord(address common.Address) string {
	return strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(address.Hex()), "0x")
}
