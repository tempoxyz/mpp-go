package chargeserver

import (
	"context"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/zone"
)

// hashPaymentFundedByCurrency reports whether a verified push payment was sent
// by the credential's payer and consists only of the expected transfers of the
// charge currency. Only then does the receipt report the funding currency; a
// lookup failure or any other call pattern leaves it unset without failing the
// already verified payment.
func hashPaymentFundedByCurrency(ctx context.Context, credential *mpp.Credential, validated *validatedChargeCredential) bool {
	response, err := validated.rpc.SendRequest(ctx, "eth_getTransactionByHash", validated.payload.Hash)
	if err != nil || response.CheckError() != nil {
		return false
	}
	transaction, ok := response.Result.(map[string]any)
	if !ok || !tempo.AddressFromCommon(validated.sender).EqualString(asString(transaction["from"])) {
		return false
	}
	var calls []any
	if rawCalls, ok := transaction["calls"].([]any); ok {
		calls = rawCalls
	} else if to := asString(transaction["to"]); transaction["to"] != nil && to != "" {
		calls = []any{map[string]any{"to": to, "input": transaction["input"], "value": transaction["value"]}}
	}
	request := validated.request
	terms, err := request.Terms()
	if err != nil {
		return false
	}
	expected := expectedPushTransfers(request)
	if len(calls) != len(expected) {
		return false
	}
	actual := make([]decodedTransfer, 0, len(calls))
	for _, rawCall := range calls {
		call, ok := rawCall.(map[string]any)
		if !ok || !terms.Currency.EqualString(asString(call["to"])) {
			return false
		}
		if value, ok := call["value"].(string); ok && value != "" {
			if amount, err := tempo.ParseHexBigInt(value); err != nil || amount.Sign() != 0 {
				return false
			}
		}
		data, ok := call["data"].(string)
		if !ok {
			data, _ = call["input"].(string)
		}
		raw, err := hexutil.Decode(data)
		if err != nil {
			return false
		}
		decoded, ok := decodeCallTransfer(raw)
		if !ok {
			return false
		}
		actual = append(actual, decoded)
	}
	return matchTransfers(actual, expected, credential.Challenge.Realm, credential.Challenge.ID)
}

// TODO(tempo-go): extract the Tempo transaction/receipt matching and fee-payer
// verification helpers below once tempo-go exposes a shared verifier surface for
// TIP-20 charge flows.

func transactionMatches(tx *tempotx.Tx, request tempo.ChargeRequest, realm, challengeID string) bool {
	actual, ok := transactionTransfers(tx, request)
	return ok && matchTransfers(actual, expectedTransfers(request), realm, challengeID)
}

// transactionTransfers decodes a transaction's calls, which must all be
// plain TIP-20 transfers of the charge currency, one per expected transfer.
func transactionTransfers(tx *tempotx.Tx, request tempo.ChargeRequest) ([]decodedTransfer, bool) {
	terms, err := request.Terms()
	if err != nil || len(tx.Calls) != len(request.MethodDetails.Splits)+1 || len(tx.AccessList) != 0 {
		return nil, false
	}
	actual := make([]decodedTransfer, 0, len(tx.Calls))
	for _, call := range tx.Calls {
		if call.To == nil || *call.To != terms.Currency.Common() {
			return nil, false
		}
		if call.Value != nil && call.Value.Sign() != 0 {
			return nil, false
		}
		decoded, ok := decodeCallTransfer(call.Data)
		if !ok {
			return nil, false
		}
		actual = append(actual, decoded)
	}
	return actual, true
}

// boundToChallenge reports whether a transfer carries an attribution memo
// for this challenge's realm and ID. matchTransfers rejects such a memo on
// every other challenge of the realm, including one that configures it as
// its methodDetails.memo or a split memo, so the payment can pay no other.
func boundToChallenge(transfers []decodedTransfer, realm, challengeID string) bool {
	for _, transfer := range transfers {
		if transfer.hasMemo && tempo.VerifyAttributionServer(transfer.memo, realm) && tempo.VerifyAttributionChallenge(transfer.memo, challengeID) {
			return true
		}
	}
	return false
}

func receiptMatches(receipt map[string]any, credential *mpp.Credential, request tempo.ChargeRequest, sourceAddress string) bool {
	actual, ok := receiptTransfers(receipt, request, sourceAddress)
	return ok && matchTransfers(actual, expectedTransfers(request), credential.Challenge.Realm, credential.Challenge.ID)
}

// receiptTransfers decodes a receipt's charge-currency transfers from
// sourceAddress, skipping fee-controller transfers and collapsing each
// TransferWithMemo with its paired Transfer log.
func receiptTransfers(receipt map[string]any, request tempo.ChargeRequest, sourceAddress string) ([]decodedTransfer, bool) {
	logs, ok := receipt["logs"].([]any)
	terms, err := request.Terms()
	if !ok || err != nil {
		return nil, false
	}
	var source tempo.Address
	if sourceAddress != "" {
		if source, err = tempo.ParseAddress(sourceAddress); err != nil {
			return nil, false
		}
	}
	expected := expectedTransfers(request)
	actual := make([]decodedTransfer, 0, len(logs))
	for _, rawLog := range logs {
		entry, ok := rawLog.(map[string]any)
		if !ok || !terms.Currency.EqualString(asString(entry["address"])) {
			continue
		}
		topics, ok := entry["topics"].([]any)
		if !ok || len(topics) < 3 {
			continue
		}
		// Only a Transfer or TransferWithMemo log is decoded: any other log of
		// the currency, whatever its topics, is skipped.
		decoded, ok := decodeLogTransfer(topics, entry)
		if !ok {
			continue
		}
		fromAddress, okFrom := tempo.AddressFromTopic(asString(topics[1]))
		toAddress, okTo := tempo.AddressFromTopic(asString(topics[2]))
		if !okFrom || !okTo {
			return nil, false
		}
		// A Zone portal's payout pays a withdrawal, which only its zone
		// credential redeems; a settlement transaction batches many, so its
		// hash can't be claimed for one. Skip portal transfers whatever the
		// source, so a hash credential never redeems them.
		if zone.IsPortalAddress(fromAddress.Common()) {
			continue
		}
		if sourceAddress != "" && !fromAddress.Equal(source) {
			continue
		}
		decoded.recipient = toAddress
		if isFeeControllerTransfer(fromAddress, decoded.recipient, decoded.amount, expected) {
			continue
		}
		actual = append(actual, decoded)
	}
	return canonicalReceiptTransfers(actual)
}

func isFeeControllerTransfer(fromAddress, recipient tempo.Address, amount mpp.Amount, expected []expectedTransfer) bool {
	feeController := tempo.AddressFromCommon(feeControllerAddress)
	if fromAddress != feeController && recipient != feeController {
		return false
	}
	for _, transfer := range expected {
		if transfer.recipient == recipient && transfer.amount.Equal(amount) {
			return false
		}
	}
	return true
}

// Tempo TIP-20 emits a standard Transfer alongside TransferWithMemo for the same
// logical payment. Collapse those paired logs so receipt matching counts the
// payment once while still rejecting unrelated extra transfers.
func canonicalReceiptTransfers(transfers []decodedTransfer) ([]decodedTransfer, bool) {
	canonical := append([]decodedTransfer(nil), transfers...)
	skipped := make([]bool, len(canonical))
	for index, transfer := range canonical {
		if !transfer.hasMemo {
			continue
		}
		if paired := pairedTransferIndex(canonical, index, skipped); paired >= 0 {
			skipped[paired] = true
		} else {
			return nil, false
		}
	}
	result := make([]decodedTransfer, 0, len(canonical))
	for index, transfer := range canonical {
		if skipped[index] {
			continue
		}
		result = append(result, transfer)
	}
	return result, true
}

func pairedTransferIndex(transfers []decodedTransfer, memoIndex int, skipped []bool) int {
	withMemo := transfers[memoIndex]
	for index, transfer := range transfers {
		if index == memoIndex || transfer.hasMemo || skipped[index] {
			continue
		}
		if transfer.amount.Equal(withMemo.amount) && transfer.recipient == withMemo.recipient {
			return index
		}
	}
	return -1
}

type expectedTransfer struct {
	amount       mpp.Amount
	allowAnyMemo bool
	memo         string
	recipient    tempo.Address
	// requireAttribution requires the attribution memo for the challenge's
	// realm and ID.
	requireAttribution bool
}

type decodedTransfer struct {
	amount    mpp.Amount
	hasMemo   bool
	memo      string
	recipient tempo.Address
}

// expectedPushTransfers is expectedTransfers for a push (hash) credential:
// the primary transfer must carry the attribution memo for the challenge's
// realm and ID. A hash credential proves only that some transfer reached the
// recipient, and its source is unsigned, so the attribution memo is what ties
// the transfer to this challenge; otherwise anyone could claim an unrelated
// transfer's hash. A configured methodDetails.memo, which every payer on the
// route carries, cannot do that, so validateHash refuses hash credentials for
// it and servers never offer push mode with one.
func expectedPushTransfers(request tempo.ChargeRequest) []expectedTransfer {
	transfers := expectedTransfers(request)
	transfers[0].allowAnyMemo = false
	transfers[0].memo = ""
	transfers[0].requireAttribution = true
	return transfers
}

// expectedTransactionTransfers is expectedTransfers for a pull (transaction)
// credential answering a challenge with the given body digest. A challenge
// with a body digest binds the body only through a transaction that names it,
// so its primary transfer must carry the challenge's attribution memo, as
// mppx requires. A configured methodDetails.memo is still matched exactly;
// serverMemoUnbound refuses one that is not this attribution memo.
func expectedTransactionTransfers(request tempo.ChargeRequest, digest string) []expectedTransfer {
	transfers := expectedTransfers(request)
	if digest != "" && request.MethodDetails.Memo == "" {
		transfers[0].allowAnyMemo = false
		transfers[0].requireAttribution = true
	}
	return transfers
}

// expectedTransfers returns the transfers a pull (transaction) credential's
// transaction must make. Each transfer's attribution memo is optional here;
// validateTransaction then requires one bound to the challenge on some
// transfer of an unsponsored transaction without a methodDetails.memo.
//
// A request whose amounts or addresses do not parse, or whose splits exceed
// the total, has none, so nothing matches it.
func expectedTransfers(request tempo.ChargeRequest) []expectedTransfer {
	// The primary transfer carries the server's methodDetails.memo exactly
	// when one is set. Otherwise its attribution memo is optional, as for a
	// split without a memo: it may carry none or any memo but an attribution
	// memo for another challenge or realm.
	transfers, err := request.Transfers(request.MethodDetails.Memo)
	if err != nil {
		return nil
	}
	expected := make([]expectedTransfer, 0, len(transfers))
	for _, transfer := range transfers {
		expected = append(expected, expectedTransfer{
			amount:       transfer.Amount,
			recipient:    transfer.Recipient,
			allowAnyMemo: transfer.Memo == "",
			memo:         transfer.Memo,
		})
	}
	return expected
}

func decodeCallTransfer(data []byte) (decodedTransfer, bool) {
	dataHex := strings.TrimPrefix(strings.ToLower(common.Bytes2Hex(data)), "0x")
	if len(dataHex) < 8 {
		return decodedTransfer{}, false
	}
	selector := dataHex[:8]
	switch selector {
	case tempo.TransferSelector:
		if len(dataHex) != tempo.TransferCalldataLength*2 {
			return decodedTransfer{}, false
		}
	case tempo.TransferWithMemoSelector:
		if len(dataHex) != tempo.TransferWithMemoCalldataLength*2 {
			return decodedTransfer{}, false
		}
	default:
		return decodedTransfer{}, false
	}
	decoded := decodedTransfer{
		recipient: tempo.AddressFromCommon(common.HexToAddress("0x" + dataHex[8+24:8+64])),
		amount:    mpp.AmountFromBytes(common.FromHex("0x" + dataHex[72:136])),
	}
	switch selector {
	case tempo.TransferSelector:
		return decoded, true
	case tempo.TransferWithMemoSelector:
		decoded.hasMemo = true
		decoded.memo = "0x" + dataHex[136:200]
		return decoded, true
	default:
		return decodedTransfer{}, false
	}
}

func decodeLogTransfer(topics []any, entry map[string]any) (decodedTransfer, bool) {
	raw, err := tempo.ParseHexBigInt(asString(entry["data"]))
	if err != nil {
		return decodedTransfer{}, false
	}
	amount, err := mpp.NewAmount(raw)
	if err != nil {
		return decodedTransfer{}, false
	}
	decoded := decodedTransfer{amount: amount}
	switch topic0 := asString(topics[0]); {
	case strings.EqualFold(topic0, tempo.TransferTopic.Hex()):
		return decoded, true
	case strings.EqualFold(topic0, tempo.TransferWithMemoTopic.Hex()) && len(topics) >= 4:
		decoded.hasMemo = true
		decoded.memo = asString(topics[3])
		return decoded, true
	default:
		return decodedTransfer{}, false
	}
}

func matchTransfers(actual []decodedTransfer, expected []expectedTransfer, realm, challengeID string) bool {
	if len(actual) != len(expected) {
		return false
	}
	used := make([]bool, len(actual))
	ordered := append([]expectedTransfer(nil), expected...)
	sortExpectedTransfers(ordered)
	for _, want := range ordered {
		matched := false
		for index, got := range actual {
			if used[index] {
				continue
			}
			if got.recipient != want.recipient || !got.amount.Equal(want.amount) {
				continue
			}
			if want.requireAttribution {
				if got.hasMemo && tempo.IsAttributionMemo(got.memo) &&
					tempo.VerifyAttributionServer(got.memo, realm) && tempo.VerifyAttributionChallenge(got.memo, challengeID) {
					used[index] = true
					matched = true
					break
				}
				continue
			}
			if want.memo != "" {
				// A configured memo that is this realm's attribution memo for
				// another challenge never matches: a payment carrying it is
				// bound to that challenge, whose replay key may expire (see
				// boundToChallenge). Another realm's attribution memo, such
				// as a partner's split memo, still matches.
				if tempo.IsAttributionMemo(want.memo) && tempo.VerifyAttributionServer(want.memo, realm) &&
					!tempo.VerifyAttributionChallenge(want.memo, challengeID) {
					continue
				}
				if got.hasMemo && strings.EqualFold(got.memo, want.memo) {
					used[index] = true
					matched = true
					break
				}
				continue
			}
			// A transfer without a configured memo accepts any memo except
			// an attribution memo for another realm or challenge. Otherwise
			// one payment could carry memos for two challenges and pay
			// both: here and, as a push credential, at the realm and
			// challenge its memo names, which keeps its own replay
			// records, or here again once the first replay marker expires.
			// Memos the server configured are matched exactly above.
			if want.allowAnyMemo && got.hasMemo && tempo.IsAttributionMemo(got.memo) &&
				(!tempo.VerifyAttributionServer(got.memo, realm) || !tempo.VerifyAttributionChallenge(got.memo, challengeID)) {
				continue
			}
			if want.allowAnyMemo || !got.hasMemo {
				used[index] = true
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// hasChallengeNonce reports whether a credential's challenge carries a
// per-issuance nonce (challengemeta.NonceKey, or the legacy
// challengemeta.LegacyNonceKey) in the opaque metadata its HMAC covers, as
// mppx's ChallengeMeta.hasNonce.
func hasChallengeNonce(challenge mpp.ChallengeEcho) bool {
	_, ok := challenge.Opaque[challengemeta.NonceKey]
	if !ok {
		_, ok = challenge.Opaque[challengemeta.LegacyNonceKey]
	}
	return ok
}

// serverMemoUnbound reports whether a challenge with a body digest sets a
// methodDetails.memo other than its own attribution memo. Such a challenge
// binds its body only through a transaction that names it, so a memo shared
// by the route cannot stand in for the attribution memo, as in mppx.
func serverMemoUnbound(request tempo.ChargeRequest, digest, realm, challengeID string) bool {
	memo := request.MethodDetails.Memo
	if digest == "" || memo == "" {
		return false
	}
	return !tempo.VerifyAttributionServer(memo, realm) || !tempo.VerifyAttributionChallenge(memo, challengeID)
}

// errMemoNotBound rejects a payment whose transfer carries an attribution
// memo for another challenge, or none where this challenge's is required:
// a push payment, or an unsponsored pull payment (validateTransaction).
func errMemoNotBound() error {
	return mpp.ErrVerificationFailed("transaction memo is not bound to this challenge")
}

// matchPushTransfers matches a push (hash) payment's expected transfers
// against the receipt's transfers and returns the transfers it counted, and
// whether it skipped any. Unlike matchTransfers, the receipt may hold
// transfers that pay other challenges of this realm: a transaction can batch
// payments for several challenges, so a transfer carrying this realm's
// attribution memo for another challenge is skipped. Any other extra
// transfer, including one carrying another realm's attribution memo, is
// still rejected: a pull payment that another realm settled can carry this
// challenge's memo on a split that realm configured, and counting it here
// would pay twice. The primary transfer must carry this challenge's
// attribution memo. A split prefers a transfer carrying it, falls back to the
// first other eligible transfer, and never counts a transfer carrying another
// challenge's attribution memo.
func matchPushTransfers(actual []decodedTransfer, expected []expectedTransfer, binding memoBinding) ([]decodedTransfer, bool, error) {
	used := make([]bool, len(actual))
	ordered := append([]expectedTransfer(nil), expected...)
	sortExpectedTransfers(ordered)
	matched := make([]decodedTransfer, 0, len(ordered))
	for _, want := range ordered {
		// fallback is the first eligible transfer without this challenge's
		// attribution memo, used when none carries it.
		match, fallback, unbound := -1, -1, false
		for index, got := range actual {
			if used[index] || got.recipient != want.recipient || !got.amount.Equal(want.amount) {
				continue
			}
			bound := got.hasMemo && binding.bound(got.memo)
			switch {
			case want.requireAttribution:
				if bound {
					match = index
				} else {
					unbound = true
				}
			case want.memo != "":
				// As in matchTransfers: a configured memo that is this realm's
				// attribution memo for another challenge never matches.
				if binding.otherChallenge(want.memo) {
					continue
				}
				if got.hasMemo && strings.EqualFold(got.memo, want.memo) {
					match = index
				}
			case got.hasMemo && tempo.IsAttributionMemo(got.memo) && !bound:
				// Another challenge's attribution memo never counts toward this one.
				unbound = true
			case bound:
				match = index
			case want.allowAnyMemo || !got.hasMemo:
				if fallback == -1 {
					fallback = index
				}
			}
			if match != -1 {
				break
			}
		}
		if match == -1 {
			match = fallback
		}
		if match == -1 {
			if unbound {
				return nil, false, errMemoNotBound()
			}
			return nil, false, mpp.ErrVerificationFailed("transaction receipt does not satisfy the charge request")
		}
		used[match] = true
		matched = append(matched, actual[match])
	}
	skipped := false
	for index, got := range actual {
		if used[index] {
			continue
		}
		if !got.hasMemo || !binding.otherChallenge(got.memo) {
			return nil, false, mpp.ErrVerificationFailed("transaction receipt does not satisfy the charge request")
		}
		skipped = true
	}
	return matched, skipped, nil
}

// memoBinding matches attribution memos against one challenge's realm and
// ID, whatever their client. It hashes the realm and challenge ID once, not
// per memo.
type memoBinding struct {
	// server and nonce are the hex realm and challenge segments of the
	// challenge's attribution memo.
	server, nonce string
}

func newMemoBinding(realm, challengeID string) memoBinding {
	expected := strings.ToLower(tempo.EncodeAttribution(realm, "", challengeID))
	// Hex offsets after "0x": the server fingerprint is bytes 5 to 15, the
	// challenge nonce bytes 25 to 32.
	binding := memoBinding{server: expected[12:32]}
	if challengeID != "" {
		binding.nonce = expected[52:]
	}
	return binding
}

// segments returns an attribution memo's realm and challenge segments.
func (memoBinding) segments(memo string) (server, nonce string, ok bool) {
	if !tempo.IsAttributionMemo(memo) {
		return "", "", false
	}
	memo = "0x" + strings.TrimPrefix(strings.ToLower(memo), "0x")
	return memo[12:32], memo[52:], true
}

// bound reports whether memo is the challenge's attribution memo.
func (b memoBinding) bound(memo string) bool {
	server, nonce, ok := b.segments(memo)
	return ok && b.nonce != "" && server == b.server && nonce == b.nonce
}

// otherChallenge reports whether memo is an attribution memo for this realm
// and another challenge.
func (b memoBinding) otherChallenge(memo string) bool {
	server, nonce, ok := b.segments(memo)
	return ok && server == b.server && nonce != b.nonce
}

func sortExpectedTransfers(transfers []expectedTransfer) {
	for i := 0; i < len(transfers)-1; i++ {
		for j := i + 1; j < len(transfers); j++ {
			if transferPriority(transfers[j]) < transferPriority(transfers[i]) {
				transfers[i], transfers[j] = transfers[j], transfers[i]
			}
		}
	}
}

func transferPriority(transfer expectedTransfer) int {
	if transfer.memo != "" || transfer.requireAttribution {
		return 0
	}
	if transfer.allowAnyMemo {
		return 1
	}
	return 2
}
