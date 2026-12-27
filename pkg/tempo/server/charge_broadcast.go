package chargeserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	"github.com/tempoxyz/tempo-go/pkg/keychain"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/txsend"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/zone"
)

func (i *Intent) broadcastCredential(
	ctx context.Context,
	credential *mpp.Credential,
	validated *validatedChargeCredential,
) (*mpp.Receipt, error) {
	switch validated.payload.Type {
	case tempo.CredentialTypeHash:
		hash := validated.payload.Hash
		// Look up the funding currency before consuming the hash, so a slow or
		// failed lookup never leaves the hash used without a delivered receipt.
		options := []mpp.ReceiptOption{mpp.WithExternalID(validated.request.ExternalID)}
		if hashPaymentFundedByCurrency(ctx, credential, validated) {
			options = append(options, mpp.WithFundingCurrency(validated.request.Currency))
		}
		accepted, err := i.claimReplayKey(ctx, credential, validated, tempo.ChargeStoreKey(hash))
		if err != nil {
			return nil, err
		}
		if !accepted {
			return nil, mpp.ErrCredentialReplayed("transaction hash already used")
		}
		return mpp.Success(tempo.MethodName, hash, options...), nil
	case tempo.CredentialTypeProof:
		challengeID := credential.Challenge.ID
		accepted, err := i.claimReplayKey(ctx, credential, validated, tempo.ChargeProofStoreKey(challengeID))
		if err != nil {
			return nil, err
		}
		if !accepted {
			return nil, mpp.ErrCredentialReplayed("proof credential already used")
		}
		return mpp.Success(tempo.MethodName, challengeID, mpp.WithExternalID(validated.request.ExternalID)), nil
	case tempo.CredentialTypeTransaction:
		return i.broadcastTransaction(ctx, credential, validated)
	case tempo.CredentialTypeZone:
		// One withdrawal pays one challenge: claim its portal and sender tag,
		// since one settlement transaction can settle several withdrawals.
		key := tempo.ChargeZoneWithdrawalStoreKey(zone.PortalAddress(validated.payload.ZoneID).Hex(), validated.payload.SenderTag)
		accepted, err := i.claimReplayKey(ctx, credential, validated, key)
		if err != nil {
			return nil, err
		}
		if !accepted {
			return nil, mpp.ErrCredentialReplayed("zone withdrawal has already been used")
		}
		// validateZone checked that the withdrawal paid the request's
		// currency, so the receipt reports it as the funding currency, as for
		// hash and transaction payments.
		return mpp.Success(tempo.MethodName, validated.payload.Hash,
			mpp.WithExternalID(validated.request.ExternalID),
			mpp.WithFundingCurrency(validated.request.Currency)), nil
	default:
		return nil, mpp.ErrInvalidPayload(fmt.Sprintf("unsupported credential type %q", validated.payload.Type))
	}
}

func (i *Intent) broadcastTransaction(
	ctx context.Context,
	credential *mpp.Credential,
	validated *validatedChargeCredential,
) (receipt *mpp.Receipt, err error) {
	request := validated.request
	rpc := validated.rpc
	sender := validated.sender
	tx := validated.tx
	// Only a successful settlement consumes the credential, as in mppx: a
	// signed transaction can be included at most once, so a retry after any
	// failure re-broadcasts it and recovers its receipt instead of being
	// rejected as a replay. Every replay claim taken below is released when
	// settlement fails, even after the broadcast, unless the transaction was
	// included: a reverted transaction, or one whose receipt does not satisfy
	// the charge, can never pay the challenge, so its credential stays used.
	var claimedKeys []string
	// owner owns this attempt's replay claims, so releasing them never
	// frees a claim another attempt made, as mppx's owned claims.
	owner, err := newClaimOwner()
	if err != nil {
		return nil, err
	}
	included := false
	// sponsorAddress is the fee payer that co-signed a sponsored transaction.
	var sponsorAddress common.Address
	senderSimulated := false
	// senderSigned is the sender-signed transaction before a local fee payer
	// co-signs it.
	var senderSigned *tempotx.Tx
	defer func() {
		if err == nil || included {
			return
		}
		// Release with a context the request cannot cancel, so a client
		// disconnect does not strand the claim.
		releaseCtx := context.WithoutCancel(ctx)
		for _, key := range claimedKeys {
			if releaseErr := store.ReleaseClaim(releaseCtx, i.store, key, owner); releaseErr != nil {
				receipt = nil
				err = withReplayReleaseError(err, releaseErr)
			}
		}
	}()
	// Store writes and the receipt wait after the send must not depend on the
	// request context: abandoning them on a client disconnect would leave the
	// payment's outcome unrecorded.
	storeCtx := context.WithoutCancel(ctx)
	// sponsoredClientHash is the sender-signed hash of a sponsored
	// transaction, which identifies it across fee payer signatures.
	var sponsoredClientHash string
	// settle completes a payment whose included receipt was found.
	settle := func(txHash string, receiptMap map[string]any) (*mpp.Receipt, error) {
		if !receiptMatches(receiptMap, credential, request, sender.Hex()) {
			return nil, mpp.ErrVerificationFailed("transaction receipt does not satisfy the charge request")
		}
		if request.MethodDetails.FeePayer {
			accepted, err := i.claimReplayKey(storeCtx, credential, validated, tempo.ChargeStoreKey(txHash), owner)
			if err != nil {
				// The payment is on chain but unrecorded: release the
				// sponsored claim so a retry finds the broadcast record
				// and settles from the receipt.
				included = false
				return nil, err
			}
			if !accepted {
				// Another payment holds the hash, which stays claimed:
				// release the sponsored claim, as mppx does, so every retry
				// gets the same answer.
				included = false
				return nil, i.transactionReplayError(storeCtx, rpc, txHash, credential.Challenge.ID)
			}
		}
		i.forgetBroadcast(storeCtx, txHash, sponsoredClientHash)
		// transactionMatches accepted only the expected transfers of the
		// charge currency, so that currency funded the payment.
		return mpp.Success(
			tempo.MethodName,
			txHash,
			mpp.WithExternalID(request.ExternalID),
			mpp.WithFundingCurrency(request.Currency),
		), nil
	}
	// settleRecovered settles a transaction this server broadcast for this
	// challenge on an earlier attempt that landed without being settled:
	// after a failed receipt wait or replay store write, or an unknown
	// outcome. The replay key is still claimed atomically, so it settles
	// once.
	settleRecovered := func(txHash string, receiptMap map[string]any) (*mpp.Receipt, error) {
		if !request.MethodDetails.FeePayer {
			key := tempo.ChargeStoreKey(txHash)
			accepted, err := i.claimReplayKey(ctx, credential, validated, key, owner)
			if err != nil {
				return nil, err
			}
			if !accepted {
				return nil, i.transactionReplayError(ctx, rpc, txHash, credential.Challenge.ID)
			}
			claimedKeys = append(claimedKeys, key)
		}
		// An included transaction can never be broadcast again, whether or
		// not it succeeded, so its claims stay.
		included = true
		if asString(receiptMap["status"]) != "0x1" {
			// txHash is the final transaction this server broadcast.
			return nil, transactionRevertedError(txHash)
		}
		return settle(txHash, receiptMap)
	}

	if request.MethodDetails.FeePayer {
		// Preserve reservations from earlier versions while their credentials remain valid.
		if err := i.rejectUsedCredential(ctx, legacySponsoredChallengeStoreKey(credential.Challenge.ID), "fee payer challenge already used"); err != nil {
			return nil, err
		}
		clientTxHash, err := sponsoredTransactionHash(tx, sender)
		if err != nil {
			return nil, mpp.ErrMalformedCredential("failed to hash fee payer transaction")
		}
		sponsoredClientHash = clientTxHash
		sponsoredClaimKey := tempo.ChargeSponsoredTransactionStoreKey(clientTxHash)
		// Answer replays before state-dependent simulations: once the first
		// payment has moved funds, a replayed simulation can fail and would
		// otherwise send a fresh 402 challenge. The claim below stays atomic.
		if err := i.rejectUsedCredential(ctx, sponsoredClaimKey, "sponsored transaction already used"); err != nil {
			return nil, err
		}
		// A retry of a sponsored transaction this server broadcast for this
		// challenge, which landed without being settled, settles from its
		// receipt. Look it up before the sender simulation, which fails on
		// the spent nonce, and before a hosted fee payer re-signs it, which
		// may give another hash.
		recoveredHash, recoveredReceipt, err := i.recoverSponsoredBroadcast(ctx, rpc, clientTxHash, credential.Challenge.ID)
		if err != nil {
			return nil, err
		}
		if recoveredReceipt != nil {
			accepted, err := i.claimReplayKey(ctx, credential, validated, sponsoredClaimKey, owner)
			if err != nil {
				return nil, err
			}
			if !accepted {
				return nil, mpp.ErrCredentialReplayed("sponsored transaction already used")
			}
			claimedKeys = append(claimedKeys, sponsoredClaimKey)
			return settleRecovered(recoveredHash, recoveredReceipt)
		}
		// A local fee payer re-signs a retry identically, so its co-signed
		// transaction is simulated below only once it is known not to be on
		// chain yet. A remote fee payer may not, so keep screening the sender
		// before claiming and asking it to sign.
		if i.feePayerSigner == nil {
			if err := simulateSponsoredSenderExecution(ctx, rpc, tx); err != nil {
				return nil, mpp.WithPaymentStage(err, stagePreflightSponsorship)
			}
			senderSimulated = true
		}
		accepted, err := i.claimReplayKey(ctx, credential, validated, sponsoredClaimKey, owner)
		if err != nil {
			return nil, err
		}
		if !accepted {
			return nil, mpp.ErrCredentialReplayed("sponsored transaction already used")
		}
		claimedKeys = append(claimedKeys, sponsoredClaimKey)
		if err := validateFeePayerDeadline(tx.ValidBefore, i.clock()); err != nil {
			return nil, err
		}
		feeToken := validated.feeToken
		if i.feePayerSigner != nil {
			unsigned := *tx
			senderSigned = &unsigned
			tx.FeeToken = feeToken
			tx.AwaitingFeePayer = false
			if err := tempotx.AddFeePayerSignature(tx, i.feePayerSigner); err != nil {
				return nil, mpp.WithPaymentStage(mpp.ErrVerificationFailed("failed to co-sign fee payer transaction"), stagePrepareSponsoredTransaction)
			}
		} else if i.hostedFeePayer != nil {
			// As mppx's fillHostedFeePayerTransaction: only the sponsor's
			// signature and fee token are taken from its answer; every
			// sender-committed field stays the client's, and the sponsor is
			// recovered from the signature below.
			signature, hostedFeeToken, err := i.hostedFeePayer.fill(ctx, tx)
			if err != nil {
				return nil, mpp.WithPaymentStage(err, stageFillHostedFeePayerTransaction)
			}
			if i.feeTokens != nil && !slices.Contains(i.feeTokens, hostedFeeToken) {
				return nil, mpp.WithPaymentStage(mpp.ErrInvalidPayload("fee payer transaction fee token is not supported"), stageFillHostedFeePayerTransaction)
			}
			tx.FeeToken = hostedFeeToken
			tx.AwaitingFeePayer = false
			tx.FeePayerSignature = signature
			feeToken = hostedFeeToken
		} else {
			return nil, mpp.ErrVerificationFailed("fee payer challenge requires a configured fee payer (FeePayerSigner, FeePayerPrivateKey, FeePayerURL or HostedFeePayer)")
		}
		if !transactionMatches(tx, request, credential.Challenge.Realm, credential.Challenge.ID) {
			return nil, mpp.ErrVerificationFailed("co-signed transaction does not contain a matching Tempo transfer")
		}
		policy, err := i.sponsorPolicyFor(feeToken)
		if err != nil {
			return nil, err
		}
		if err := validateFeePayerTransaction(tx, credential.Challenge.Expires, policy); err != nil {
			return nil, mpp.WithPaymentStage(err, stageAssertTransactionPolicy)
		}
		if tx.AwaitingFeePayer {
			return nil, mpp.ErrVerificationFailed("co-signed transaction must clear the awaiting fee payer marker")
		}
		if tx.FeeToken != feeToken {
			return nil, mpp.ErrVerificationFailed("co-signed transaction fee token does not match the selected fee token")
		}
		coSignedSender, err := verifyTransactionSender(tx)
		if err != nil {
			return nil, mpp.ErrVerificationFailed("co-signed transaction failed signature verification")
		}
		if coSignedSender != sender {
			return nil, mpp.ErrVerificationFailed("co-signed transaction sender does not match the credential signer")
		}
		feePayerAddress, err := tempotx.VerifyFeePayerSignature(tx, coSignedSender)
		if err != nil {
			return nil, mpp.ErrVerificationFailed("co-signed transaction failed signature verification")
		}
		tx.From = coSignedSender
		sponsorAddress = feePayerAddress
	}
	serialized, err := tempotx.Serialize(tx, nil)
	if err != nil {
		return nil, mpp.ErrVerificationFailed("failed to serialize transaction")
	}
	// Nodes normalize accepted signature encodings before deriving transaction
	// hashes. Broadcast the same canonical envelope so replay keys match the
	// node reference.
	serialized, err = canonicalBroadcastTransaction(serialized)
	if err != nil {
		return nil, mpp.ErrVerificationFailed("failed to serialize transaction")
	}

	computedHash, err := tempotx.ComputeHash(serialized)
	if err != nil {
		return nil, mpp.ErrVerificationFailed("failed to compute transaction hash")
	}
	signedHash := computedHash.Hex()

	// A transaction already on chain never pays this credential, even when
	// this server holds no replay record for it, unless this server
	// broadcast it for this challenge (see rejectIncludedTransaction): then
	// it settles from its receipt. A local fee payer signs
	// deterministically, but without a configured FeeToken it picks the fee
	// token by live balance, so an earlier attempt may have landed the
	// sender's transaction under another allowed fee token: check those
	// envelopes too.
	onChain, err := i.rejectIncludedTransaction(ctx, rpc, signedHash, credential.Challenge.ID)
	if err != nil {
		return nil, err
	}
	if onChain != nil {
		return settleRecovered(signedHash, onChain)
	}
	if senderSigned != nil {
		for _, token := range validated.altFeeTokens {
			_, _, altHash, err := i.coSignWithFeeToken(*senderSigned, token)
			if err != nil {
				continue
			}
			onChain, err := i.rejectIncludedTransaction(ctx, rpc, altHash, credential.Challenge.ID)
			if err != nil {
				return nil, err
			}
			if onChain != nil {
				return settleRecovered(altHash, onChain)
			}
		}
	}
	if request.MethodDetails.FeePayer {
		if !senderSimulated {
			if err := simulateSponsoredSenderExecution(ctx, rpc, tx); err != nil {
				return nil, mpp.WithPaymentStage(err, stagePreflightSponsorship)
			}
		}
		// The sender's simulation above is the gas-bounded check: it
		// runs at the broadcast gas limit. The node recovers an
		// eth_call's fee payer only from its feePayerSignature, so the
		// final simulation carries one: the hosted sponsor's as it
		// signed it, or for a local fee payer a simulation-only
		// signature made now over a copy with more gas, within the
		// sponsor policy. A sponsored eth_call charges more gas than
		// the mined transaction uses, so when the final simulation
		// could not get the full sponsoredSimulationGasBuffer (always
		// for a hosted fee payer) it tolerates running out of gas.
		simulated := tx
		if i.feePayerSigner != nil {
			policy, err := i.sponsorPolicyFor(tx.FeeToken)
			if err != nil {
				return nil, err
			}
			simulated, err = feePayerSimulationTransaction(tx, i.feePayerSigner, credential.Challenge.Expires, policy)
			if err != nil {
				return nil, mpp.WithPaymentStage(mpp.ErrVerificationFailed("failed to co-sign fee payer simulation"), stagePreflightSponsorship)
			}
		}
		tolerateOutOfGas := simulated.Gas-tx.Gas < sponsoredSimulationGasBuffer
		// The fee payer co-signed above, so the exact bytes to broadcast are
		// prepared beside the final sponsored simulation.
		if err := i.simulateBesidePreparation(ctx, serialized, func() error {
			if err := simulateSponsoredTransactionExecution(ctx, rpc, simulated, tx, sponsorAddress, tolerateOutOfGas); err != nil {
				return mpp.WithPaymentStage(err, stagePreflightSponsorship)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	} else {
		// Match mppx's final pre-broadcast simulation to narrow the window
		// in which account or contract state can change after validation,
		// unless SimulateBeforeBroadcast is false: the confirmed receipt
		// still gates settlement.
		var simulate func() error
		if !i.skipBroadcastSimulation {
			simulate = func() error {
				if err := simulateTransactionExecution(ctx, rpc, tx); err != nil {
					return mpp.WithPaymentStage(err, stageSimulateTempoTransaction)
				}
				return nil
			}
		}
		if err := i.simulateBesidePreparation(ctx, serialized, simulate); err != nil {
			return nil, err
		}
	}
	if err := validateChallengeExpiry(credential, 0); err != nil {
		return nil, err
	}
	if request.MethodDetails.FeePayer {
		if err := validateFeePayerDeadline(tx.ValidBefore, i.clock()); err != nil {
			return nil, err
		}
	}

	if !request.MethodDetails.FeePayer {
		accepted, err := i.claimReplayKey(ctx, credential, validated, tempo.ChargeStoreKey(signedHash), owner)
		if err != nil {
			return nil, err
		}
		if !accepted {
			return nil, i.transactionReplayError(ctx, rpc, signedHash, credential.Challenge.ID)
		}
		claimedKeys = append(claimedKeys, tempo.ChargeStoreKey(signedHash))
	}

	var receiptMap map[string]any
	var txHash string
	// Record the broadcast before sending, so a retry can settle the
	// transaction from its receipt once it lands even when this attempt
	// fails afterwards (see rejectIncludedTransaction).
	recordedHash, recordedClient, err := i.recordBroadcast(storeCtx, credential, signedHash, sponsoredClientHash)
	if err != nil {
		return nil, err
	}
	// forgetRefused removes the records this attempt created for a
	// transaction the node refused; records an earlier attempt that did
	// broadcast it created stay.
	forgetRefused := func() {
		hash, client := "", ""
		if recordedHash {
			hash = signedHash
		}
		if recordedClient {
			client = sponsoredClientHash
		}
		i.forgetBroadcast(storeCtx, hash, client)
	}
	if txHash, err = rpc.SendRawTransaction(ctx, serialized); err != nil {
		// A first broadcast of an unsponsored transaction without this
		// challenge's attribution memo that the node already holds was
		// submitted by someone else: another server, or anyone who saw it
		// pending. Its receipt proves nothing for this credential, so this
		// attempt's record must not let a retry settle it, and the answer is
		// final: the transaction is refused as replayed, as once it lands
		// (rejectIncludedTransaction). A sponsored transaction's final bytes
		// come from this server, and a challenge-bound one pays this
		// challenge whoever sent it, so their records stay: the duplicate
		// may be this server's own send, resent by the transport.
		if txsend.IsDuplicateSubmission(err) && recordedHash && !request.MethodDetails.FeePayer && !validated.challengeBound {
			forgetRefused()
			return nil, mpp.WithPaymentStage(mpp.ErrVerificationFailed("transaction was already submitted elsewhere"), stageSendRawTransaction)
		}
		// The node may have included the transaction before its RPC reply
		// failed, or hold it from a pending earlier broadcast. The check
		// above saw it not yet on chain, so a receipt found now is for a
		// transaction included after it.
		recoveredHash, recoveredReceipt, ok := lookupConfirmedReceipt(ctx, rpc, serialized, err)
		if !ok {
			// A node that already holds the transaction, such as one an
			// earlier attempt broadcast that is still pending, may include
			// it later.
			if !isBroadcastRefused(err) {
				return nil, mpp.WithPaymentStage(broadcastOutcomeUnknown(credential.Challenge.ID), stageSendRawTransaction)
			}
			// The node refused the transaction, which may be because it is
			// already on chain from elsewhere: this attempt's record must
			// not let a retry settle it.
			forgetRefused()
			return nil, mpp.WithPaymentStage(mpp.ErrVerificationFailed("transaction submission failed"), stageSendRawTransaction)
		}
		// An included transaction can never be broadcast again, whether or
		// not it succeeded, so its claims stay.
		included = true
		if asString(recoveredReceipt["status"]) != "0x1" {
			if strings.EqualFold(recoveredHash, signedHash) {
				return nil, transactionRevertedError(signedHash)
			}
			return nil, mpp.ErrVerificationFailed("transaction reverted")
		}
		txHash, receiptMap = recoveredHash, recoveredReceipt
	} else {
		if !strings.EqualFold(txHash, signedHash) {
			forgetRefused()
			return nil, mpp.ErrVerificationFailed("broadcast transaction hash does not match the signed transaction")
		}
		receiptCtx, cancel := context.WithTimeout(storeCtx, receiptWaitBudget)
		receiptMap, err = fetchReceipt(receiptCtx, rpc, txHash)
		cancel()
		if err != nil {
			if isTransactionReverted(err) {
				included = true
				return nil, transactionRevertedError(signedHash)
			}
			return nil, broadcastOutcomeUnknown(credential.Challenge.ID)
		}
		included = true
	}
	return settle(txHash, receiptMap)
}

// keychainV1SignatureType is the legacy Keychain V1 signature type byte.
const keychainV1SignatureType = 0x03

// canonicalBroadcastTransaction rewrites a secp256k1 sender signature's
// recovery ID from 0/1 to 27/28, including the inner secp256k1 signature of
// a keychain envelope. Tempo nodes encode secp256k1 signatures that way when
// deriving the transaction hash, and so does mppx, while tempo-go serializes
// 0/1. Hashing and broadcasting the node's encoding keeps the replay key
// equal to the receipt reference.
func canonicalBroadcastTransaction(serialized string) (string, error) {
	raw, err := hexutil.Decode(serialized)
	if err != nil {
		return "", err
	}
	if len(raw) < 2 || raw[0] != 0x76 {
		return "", fmt.Errorf("expected a 0x76 Tempo transaction")
	}
	content, rest, err := rlp.SplitList(raw[1:])
	if err != nil {
		return "", err
	}
	if len(rest) != 0 {
		return "", fmt.Errorf("unexpected trailing bytes after transaction")
	}
	var (
		kind      rlp.Kind
		signature []byte
	)
	for len(content) > 0 {
		kind, signature, content, err = rlp.Split(content)
		if err != nil {
			return "", err
		}
	}
	if kind != rlp.String {
		return serialized, nil
	}
	switch {
	case len(signature) == 65:
	case len(signature) == keychain.KeychainSignatureLength &&
		(signature[0] == keychainV1SignatureType || signature[0] == keychain.KeychainSignatureType):
		// Keychain envelopes (type || root account || inner signature) wrap a
		// secp256k1 inner signature at this length, which the node re-encodes
		// the same way.
	default:
		return serialized, nil
	}
	// The signature is the transaction's last field, so its recovery ID is
	// the final byte of the envelope.
	if recoveryID := signature[len(signature)-1]; recoveryID <= 1 {
		signature[len(signature)-1] = recoveryID + 27
	}
	return hexutil.Encode(raw), nil
}

// simulateBesidePreparation runs simulate, when set, beside
// IntentConfig.PrepareBroadcast for serialized, the exact bytes about to be
// broadcast, and returns once both finish: a failure of either fails the
// payment before broadcast, and a failed simulation still waits for the
// preparation to settle so a caller cleaning up never races it.
func (i *Intent) simulateBesidePreparation(ctx context.Context, serialized string, simulate func() error) error {
	if i.prepareBroadcast == nil {
		if simulate == nil {
			return nil
		}
		return simulate()
	}
	prepared := make(chan error, 1)
	go func() {
		returned := false
		defer func() {
			if recovered := recover(); recovered != nil {
				prepared <- fmt.Errorf("tempo server: PrepareBroadcast panicked: %v", recovered)
			} else if !returned {
				// runtime.Goexit: the hook never returned.
				prepared <- errors.New("tempo server: PrepareBroadcast exited without returning")
			}
		}()
		err := i.prepareBroadcast(ctx, serialized)
		returned = true
		prepared <- err
	}()
	var simulateErr error
	if simulate != nil {
		simulateErr = simulate()
	}
	prepareErr := <-prepared
	if simulateErr != nil {
		return simulateErr
	}
	return prepareErr
}

// transactionRevertedError reports that the final signed transaction hash
// was included and reverted, so it can never settle: the caller may release
// what it held for that broadcast.
func transactionRevertedError(hash string) error {
	err := mpp.ErrVerificationFailed("transaction reverted")
	err.Details = map[string]any{"revertedTransaction": hash}
	return err
}

// isTransactionReverted reports whether fetchReceipt found a reverted receipt.
func isTransactionReverted(err error) bool {
	paymentErr, ok := err.(*mpp.PaymentError) //nolint:errorlint // fetchReceipt returns the PaymentError unwrapped
	return ok && paymentErr.Detail == "transaction reverted"
}

// broadcastOutcomeUnknown reports a receipt wait that failed after the node
// accepted the transaction without showing whether it was included. A retry
// with the same credential re-broadcasts the transaction and recovers its
// receipt while it is still pending, and settles it from its receipt once it
// is on chain, since this server recorded broadcasting it (see
// rejectIncludedTransaction).
func broadcastOutcomeUnknown(challengeID string) error {
	unknown := mpp.ErrPaymentOutcomeUnknown(challengeID)
	unknown.Detail += " Check the original transaction on chain before authorizing any further payment."
	return unknown
}

// sponsoredTransactionHash binds the verified payer to the canonical signing payload.
// Wire encodings, sponsor-selected fee tokens and alternate signatures must not
// create additional sponsorship authorizations for the same payer transaction.
func sponsoredTransactionHash(tx *tempotx.Tx, sender common.Address) (string, error) {
	payload, err := tempotx.GetSignPayload(tx)
	if err != nil {
		return "", err
	}
	return crypto.Keccak256Hash(sender.Bytes(), payload.Bytes()).Hex(), nil
}

// lookupConfirmedReceipt checks once, without rebroadcasting, whether a
// transaction whose submission returned an error was confirmed anyway.
func lookupConfirmedReceipt(ctx context.Context, rpc tempo.RPCClient, serialized string, sendErr error) (string, map[string]any, bool) {
	hash, err := tempotx.ComputeHash(serialized)
	if err != nil {
		return "", nil, false
	}
	// eth_sendRawTransaction is async, so a transaction the node accepted is
	// usually still pending when the reply fails: poll like fetchReceipt. A
	// JSON-RPC error means the node answered and rejected it, so check once,
	// unless it rejected a duplicate of a transaction it already holds.
	attempts := receiptRetryAttempts
	if isBroadcastRefused(sendErr) {
		attempts = 1
	}
	// The send may have failed because ctx ended; the lookup still needs to run.
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), receiptWaitBudget)
	defer cancel()
	for attempt := 0; attempt < attempts; attempt++ {
		response, err := rpc.SendRequest(lookupCtx, "eth_getTransactionReceipt", hash.Hex())
		if err == nil && response.CheckError() == nil {
			// The caller rejects a reverted receipt but keeps its claims.
			if receipt, ok := response.Result.(map[string]any); ok && len(receipt) > 0 {
				return hash.Hex(), receipt, true
			}
		}
		if attempt < attempts-1 {
			timer := time.NewTimer(receiptRetryDelay)
			select {
			case <-lookupCtx.Done():
				timer.Stop()
				return "", nil, false
			case <-timer.C:
			}
		}
	}
	return "", nil, false
}

// isBroadcastRefused reports whether eth_sendRawTransaction failed with the
// node's definite rejection of the transaction: a JSON-RPC error that is not
// a duplicate of a transaction it already holds, an internal error (-32603),
// EIP-7966's timeout (code 4) or a proxy's timeout, after any of which the
// transaction may still land.
func isBroadcastRefused(err error) bool {
	var rpcErr *temporpc.JSONRPCError
	if !errors.As(err, &rpcErr) || txsend.IsDuplicateSubmission(err) {
		return false
	}
	if rpcErr.Code == -32603 || rpcErr.Code == 4 {
		return false
	}
	message := strings.ToLower(rpcErr.Message)
	return !strings.Contains(message, "timeout") && !strings.Contains(message, "timed out")
}

// isOwnBroadcast reports whether this server recorded broadcasting the
// transaction with hash for challengeID (see recordBroadcast).
func (i *Intent) isOwnBroadcast(ctx context.Context, hash, challengeID string) (bool, error) {
	recorded, exists, err := i.store.Get(ctx, broadcastStoreKey(hash))
	if err != nil {
		return false, err
	}
	return exists && recorded == challengeID, nil
}

// transactionReplayError is the answer for a transaction credential whose
// hash is already claimed, mppx's transactionReplayError. A retry of a
// transaction this server broadcast for challengeID, which is on chain but
// whose transfer a hash payment already counted, fails verification.
// Anything else, a failed lookup included, is a replay (invalid-challenge).
//
// Hash payments claim a verified transfer without an owner, while
// transaction attempts claim it with one, so an attempt in flight or already
// settled stays a replay even when its broadcast record could not be deleted.
func (i *Intent) transactionReplayError(ctx context.Context, rpc tempo.RPCClient, hash, challengeID string) error {
	const reason = "transaction hash already used"
	replayed := mpp.ErrCredentialReplayed(reason)
	value, exists, err := i.store.Get(ctx, tempo.ChargeStoreKey(hash))
	if err != nil || !exists {
		return replayed
	}
	expiresAt, isMarker := store.MarkerExpiry(value)
	// Only the owner is read here: MarkerExpiry accepts any numeric expiry.
	var claim struct {
		Owner *string `json:"owner"`
	}
	if !isMarker || !expiresAt.After(time.Now()) || json.Unmarshal([]byte(value), &claim) != nil || claim.Owner != nil {
		return replayed
	}
	if own, err := i.isOwnBroadcast(ctx, hash, challengeID); err != nil || !own {
		return replayed
	}
	response, err := rpc.SendRequest(ctx, "eth_getTransactionReceipt", hash)
	if err != nil || response.CheckError() != nil {
		return replayed
	}
	receipt, _ := response.Result.(map[string]any)
	if asString(receipt["status"]) != "0x1" || !strings.EqualFold(asString(receipt["transactionHash"]), hash) {
		return replayed
	}
	return mpp.ErrVerificationFailed(reason)
}

// isOwnSponsoredBroadcast reports whether this server recorded broadcasting
// the sponsored transaction with sender-signed hash clientHash for
// challengeID (recordBroadcast).
func (i *Intent) isOwnSponsoredBroadcast(ctx context.Context, clientHash, challengeID string) (bool, error) {
	recorded, exists, err := i.store.Get(ctx, broadcastSponsoredStoreKey(clientHash))
	if err != nil {
		return false, err
	}
	recordedChallenge, hash, ok := strings.Cut(recorded, " ")
	return exists && ok && recordedChallenge == challengeID && hash != "", nil
}

// rejectIncludedTransaction looks up, once and without polling, the receipt
// of the transaction with hash before this server broadcasts it. It returns
// nil when the transaction is not on chain yet. A failed lookup fails too:
// only a transaction seen not yet on chain here may be recovered after its
// broadcast returns an error. As in mppx, a receipt for another hash fails
// verification, and a reverted one fails with Details["revertedTransaction"]
// set to hash, whoever broadcast it, since it can never settle. A successful
// one fails as a replay (invalid-challenge): another server, or an earlier
// settlement whose replay record expired or is kept elsewhere, may already
// have counted it, so it never pays a credential. The exception is a
// transaction this server broadcast itself for challengeID (recordBroadcast)
// whose settlement failed afterwards, such as on a receipt timeout, a replay
// store write error or an unknown outcome: its receipt is returned so the
// retry settles it.
func (i *Intent) rejectIncludedTransaction(ctx context.Context, rpc tempo.RPCClient, hash, challengeID string) (map[string]any, error) {
	response, err := rpc.SendRequest(ctx, "eth_getTransactionReceipt", hash)
	if err != nil || response.CheckError() != nil {
		return nil, mpp.ErrVerificationFailed("failed to check whether the transaction is already on chain")
	}
	receipt, ok := response.Result.(map[string]any)
	if !ok || len(receipt) == 0 {
		return nil, nil
	}
	if receiptHash, _ := receipt["transactionHash"].(string); receiptHash != "" && !strings.EqualFold(receiptHash, hash) {
		return nil, mpp.ErrVerificationFailed("receipt transaction hash does not match the signed transaction")
	}
	if asString(receipt["status"]) != "0x1" {
		return nil, transactionRevertedError(hash)
	}
	recorded, exists, err := i.store.Get(ctx, broadcastStoreKey(hash))
	if err != nil {
		return nil, err
	}
	if !exists || recorded != challengeID {
		return nil, mpp.ErrCredentialReplayed("transaction is already on chain")
	}
	return receipt, nil
}

// recoverSponsoredBroadcast finds the transaction this server broadcast for
// challengeID from the sponsored transaction with sender-signed hash
// clientHash, and returns its hash and receipt once it is on chain. It
// returns no receipt when there is no such broadcast or it is not on chain
// yet.
func (i *Intent) recoverSponsoredBroadcast(ctx context.Context, rpc tempo.RPCClient, clientHash, challengeID string) (string, map[string]any, error) {
	recorded, exists, err := i.store.Get(ctx, broadcastSponsoredStoreKey(clientHash))
	if err != nil {
		return "", nil, err
	}
	if !exists {
		return "", nil, nil
	}
	recordedChallenge, hash, ok := strings.Cut(recorded, " ")
	if !ok || recordedChallenge != challengeID || hash == "" {
		return "", nil, nil
	}
	receipt, err := i.rejectIncludedTransaction(ctx, rpc, hash, challengeID)
	if err != nil || receipt == nil {
		return "", nil, err
	}
	return hash, receipt, nil
}

// fetchReceipt polls until a Tempo receipt appears because tempo-go does not
// yet expose a shared wait-for-receipt helper.
func fetchReceipt(ctx context.Context, rpc tempo.RPCClient, hash string) (map[string]any, error) {
	for attempt := 0; attempt < receiptRetryAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, mpp.ErrVerificationFailed(err.Error())
		}
		response, err := rpc.SendRequest(ctx, "eth_getTransactionReceipt", hash)
		if err != nil {
			return nil, mpp.ErrVerificationFailed("failed to fetch transaction receipt")
		}
		if err := response.CheckError(); err != nil {
			return nil, mpp.ErrVerificationFailed(err.Error())
		}
		if receipt, ok := response.Result.(map[string]any); ok && len(receipt) > 0 {
			status := asString(receipt["status"])
			if status != "0x1" {
				return nil, mpp.ErrVerificationFailed("transaction reverted")
			}
			return receipt, nil
		}
		if attempt < receiptRetryAttempts-1 {
			timer := time.NewTimer(receiptRetryDelay)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
				return nil, mpp.ErrVerificationFailed(ctx.Err().Error())
			case <-timer.C:
			}
		}
	}
	return nil, mpp.ErrVerificationFailed("transaction receipt not found")
}
