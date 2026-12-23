package chargeserver

import (
	"context"
	"errors"
	"math"
	"math/big"
	"regexp"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// simulateSponsoredSenderExecution simulates a fee-sponsored transaction's
// calls from its sender, without any fee payer, at the transaction's own gas
// limit: the gas-bounded check that the broadcast cannot run out of gas. It
// carries the sender's nonce, nonce key, validity window and key
// authorization, which set the intrinsic gas, but no fee token or fee per
// gas, so the node charges no fee and (since Tempo v1.18, which checks the
// payer's fee token balance in eth_call) needs no fee token balance from a
// sender the sponsor pays for.
func simulateSponsoredSenderExecution(ctx context.Context, rpc tempo.RPCClient, tx *tempotx.Tx) error {
	callObject, err := transactionCallObject(tx)
	if err != nil {
		return mpp.ErrVerificationFailed("transaction preflight failed")
	}
	delete(callObject, "feeToken")
	delete(callObject, "maxFeePerGas")
	delete(callObject, "maxPriorityFeePerGas")
	response, err := rpc.SendRequest(ctx, "eth_call", callObject, "latest")
	if err != nil {
		return mpp.ErrVerificationFailed("transaction preflight failed")
	}
	if err := response.CheckError(); err != nil {
		return paymentSimulationFailed(&PaymentSimulationError{
			Phase:        SimulationPhaseSender,
			Sender:       tx.From,
			PaymentToken: simulationPaymentToken(tx),
			Err:          err,
		})
	}
	return nil
}

// sponsoredSimulationGasBuffer is the most gas a local fee payer's
// simulation-only signature adds over the transaction's gas limit; the fee
// payer signature binds the gas limit, so the final simulation signs a copy
// with up to this much more gas while the broadcast transaction keeps its own.
// eth_call skips fee collection, leaving the fee token's storage slots cold,
// so a sponsored eth_call needs exactly 6,000 more gas than the mined
// transaction when its calls touch the fee token and none otherwise. The
// remaining risk is a gas limit up to 6,000 short on calls that don't touch
// the fee token; a node fix that warms those slots in eth_call would remove
// the buffer.
const sponsoredSimulationGasBuffer = 6_000

// sponsoredSimulationGas returns the gas limit of tx's simulation-only copy:
// tx.Gas plus sponsoredSimulationGasBuffer, lowered to stay within the
// sponsor policy's gas cap and total fee budget (gas times maxFeePerGas), and
// never below tx.Gas.
func sponsoredSimulationGas(tx *tempotx.Tx, policy FeePayerPolicy) uint64 {
	gas := feePayerMaxGasFor(tx)
	if tx.Gas <= math.MaxUint64-sponsoredSimulationGasBuffer && tx.Gas+sponsoredSimulationGasBuffer < gas {
		gas = tx.Gas + sponsoredSimulationGasBuffer
	}
	if maxTotalFee := feePayerMaxTotalFeeFor(tx, policy); tx.MaxFeePerGas != nil && tx.MaxFeePerGas.Sign() > 0 && maxTotalFee != nil {
		budget := new(big.Int).Quo(maxTotalFee, tx.MaxFeePerGas)
		if budget.IsUint64() && budget.Uint64() < gas {
			gas = budget.Uint64()
		}
	}
	return max(gas, tx.Gas)
}

// feePayerSimulationTransaction returns a copy of the co-signed transaction
// tx for the final sponsored eth_call, its gas limit raised by up to
// sponsoredSimulationGasBuffer within policy (sponsoredSimulationGas), and
// co-signed by signer over the same fee payer payload as the broadcast
// co-signature (sender tx.From, fee token tx.FeeToken) only once the copy
// passes the same sponsor policy check as tx. tx itself is unchanged, and
// the copy is only ever simulated, never broadcast. Call it only after the
// sender's simulation passed.
func feePayerSimulationTransaction(tx *tempotx.Tx, signer *temposigner.Signer, challengeExpires string, policy FeePayerPolicy) (*tempotx.Tx, error) {
	simulation := tx.Clone()
	simulation.From = tx.From
	simulation.FeeToken = tx.FeeToken
	simulation.AwaitingFeePayer = false
	simulation.Gas = sponsoredSimulationGas(tx, policy)
	if err := validateFeePayerTransaction(simulation, challengeExpires, policy); err != nil {
		return nil, err
	}
	hash, err := tempotx.GetFeePayerSignPayload(simulation, tx.From)
	if err != nil {
		return nil, err
	}
	signature, err := signer.Sign(hash)
	if err != nil {
		return nil, err
	}
	simulation.FeePayerSignature = signature
	return simulation, nil
}

// simulateSponsoredTransactionExecution simulates the final fee-sponsored
// transaction tx from its sender with its fee payer signature, never the
// sender's. Since Tempo v1.18 an eth_call checks the fee payer's fee token
// balance (gas limit times maxFeePerGas), and the node recovers the fee payer
// only from feePayerSignature: a bare feePayer address is ignored and the
// sender is billed, which fails when the sender does not hold the sponsor's
// fee token. feePayer is sent too, as mppx does.
//
// With tolerateOutOfGas, an error that only says the call ran out of gas
// (isOutOfGasError) passes: a sponsored eth_call charges more gas than the
// mined transaction, and the caller already checked the calls at the
// broadcast gas limit with simulateSponsoredSenderExecution. Any other
// error, such as an insufficient fee token balance or a revert, fails.
func simulateSponsoredTransactionExecution(
	ctx context.Context,
	rpc tempo.RPCClient,
	tx *tempotx.Tx,
	senderTx *tempotx.Tx,
	feePayer common.Address,
	tolerateOutOfGas bool,
) error {
	callObject, err := transactionCallObject(tx, senderTx)
	if err != nil {
		return mpp.ErrVerificationFailed("transaction preflight failed")
	}
	callObject["feePayer"] = feePayer.Hex()
	if tx.FeePayerSignature != nil {
		callObject["feePayerSignature"] = rpcSignature(tx.FeePayerSignature)
	}
	response, err := rpc.SendRequest(ctx, "eth_call", callObject, "latest")
	if err != nil {
		return mpp.ErrVerificationFailed("transaction preflight failed")
	}
	if err := response.CheckError(); err != nil {
		if tolerateOutOfGas && isOutOfGasError(err) {
			return nil
		}
		return paymentSimulationFailed(&PaymentSimulationError{
			Phase:        SimulationPhaseSponsored,
			Sender:       tx.From,
			FeePayer:     &feePayer,
			PaymentToken: simulationPaymentToken(tx),
			Err:          err,
		})
	}
	return nil
}

// SimulationPhase names the preflight simulation of a fee-sponsored
// transaction that failed.
type SimulationPhase string

const (
	// SimulationPhaseSender is the simulation of the sender's calls before
	// sponsorship, without any fee payer.
	SimulationPhaseSender SimulationPhase = "sender"
	// SimulationPhaseSponsored is the simulation of the final sponsored
	// transaction, billed to its fee payer.
	SimulationPhaseSponsored SimulationPhase = "sponsored"
)

// PaymentSimulationError reports a fee-sponsored transaction whose preflight
// simulation the node rejected, such as a revert or an insufficient fee token
// balance, as mppx's PaymentSimulationError. It is the cause of the
// verification-failed "transaction preflight failed" error the charge returns,
// so the problem details sent to clients are unchanged; reach it with
// errors.As. Transport failures that never got the node's answer are not
// reported as one.
type PaymentSimulationError struct {
	// Phase is the simulation that failed.
	Phase SimulationPhase
	// Sender is the sender of the simulated transaction.
	Sender common.Address
	// FeePayer is the fee payer the sponsored simulation billed: set only in
	// SimulationPhaseSponsored.
	FeePayer *common.Address
	// PaymentToken is the TIP-20 token of the transaction's call when it is a
	// single transfer or transferWithMemo call, and nil otherwise.
	PaymentToken *common.Address
	// Err is the node's simulation error.
	Err error
}

func (e *PaymentSimulationError) Error() string {
	if e.Err == nil {
		return "payment simulation failed (" + string(e.Phase) + ")"
	}
	return "payment simulation failed (" + string(e.Phase) + "): " + e.Err.Error()
}

// Unwrap returns the node's simulation error.
func (e *PaymentSimulationError) Unwrap() error {
	return e.Err
}

// Is reports whether target is mpp.ErrVerification, so a tagged preflight
// failure still matches errors.Is(err, mpp.ErrVerification) as the untagged
// one did.
func (e *PaymentSimulationError) Is(target error) bool {
	return target == mpp.ErrVerification
}

// paymentSimulationFailed returns the verification-failed preflight error with
// simulation as its cause.
func paymentSimulationFailed(simulation *PaymentSimulationError) error {
	return mpp.ErrVerificationFailed("transaction preflight failed").WithCause(simulation)
}

// simulationPaymentToken returns the token of tx's call when tx is a single
// TIP-20 transfer or transferWithMemo call, as mppx's preflightSponsorship
// does, and nil otherwise.
func simulationPaymentToken(tx *tempotx.Tx) *common.Address {
	if len(tx.Calls) != 1 || tx.Calls[0].To == nil || len(tx.Calls[0].Data) < 4 {
		return nil
	}
	switch common.Bytes2Hex(tx.Calls[0].Data[:4]) {
	case tempo.TransferSelector, tempo.TransferWithMemoSelector:
		token := *tx.Calls[0].To
		return &token
	default:
		return nil
	}
}

// isOutOfGasError reports whether err is a JSON-RPC error from the node
// saying the call ran out of gas. Tempo nodes answer an eth_call that
// exhausts its gas limit with "out of gas: ..." (code -32003, shared with
// "insufficient fee token balance") or, below the intrinsic gas, "intrinsic
// gas too low" (code -32000), with no data, so only the message tells them
// apart. As in mppx's isOutOfGasError, only the terminal node error counts:
// the *temporpc.JSONRPCError in err's chain (it wraps nothing, so it is the
// innermost error), never a wrapper's message. The match is anchored to the
// start of the node's message, and an execution revert (code 3) or an error
// carrying revert data is never gas exhaustion, so a revert reason or wrapper
// text that merely mentions gas cannot hide another failure and let the
// payment broadcast.
func isOutOfGasError(err error) bool {
	var rpcErr *temporpc.JSONRPCError
	if !errors.As(err, &rpcErr) || rpcErr == nil || rpcErr.Code == 3 || hasRevertData(rpcErr.Data) {
		return false
	}
	return outOfGasMessage.MatchString(strings.TrimSpace(rpcErr.Message))
}

// outOfGasMessage matches the start of a node's out-of-gas message, as
// mppx's isOutOfGasError does.
var outOfGasMessage = regexp.MustCompile(`(?i)^(?:out of gas(?::|$)|intrinsic gas too low(?::|$))`)

// hasRevertData reports whether a JSON-RPC error's data field carries
// anything, such as revert data; an empty value or "0x" carries nothing.
func hasRevertData(data any) bool {
	switch value := data.(type) {
	case nil:
		return false
	case string:
		return value != "" && value != "0x"
	default:
		return true
	}
}

// rpcSignature renders a secp256k1 signature as JSON-RPC {r, s, yParity}
// hex quantities, a yParity of 0 as "0x0".
func rpcSignature(signature *temposigner.Signature) map[string]any {
	return map[string]any{
		"r":       hexutil.EncodeBig(signature.R),
		"s":       hexutil.EncodeBig(signature.S),
		"yParity": hexutil.EncodeUint64(uint64(signature.YParity)),
	}
}

func simulateTransactionExecution(ctx context.Context, rpc tempo.RPCClient, tx *tempotx.Tx) error {
	callObject, err := transactionCallObject(tx)
	if err != nil {
		return mpp.ErrVerificationFailed("transaction preflight failed")
	}
	return simulateCall(ctx, rpc, callObject)
}

func simulateCall(ctx context.Context, rpc tempo.RPCClient, callObject map[string]any) error {
	response, err := rpc.SendRequest(ctx, "eth_call", callObject, "latest")
	if err != nil {
		return mpp.ErrVerificationFailed("transaction preflight failed")
	}
	if err := response.CheckError(); err != nil {
		return mpp.ErrVerificationFailed("transaction preflight failed")
	}
	return nil
}

// transactionCallObject renders tx as an eth_call request without its
// signatures (simulateSponsoredTransactionExecution adds the fee payer's), with its keyAuthorization as viem formats it (ox
// KeyAuthorization.toRpc), as mppx simulates a transaction.
func transactionCallObject(tx *tempotx.Tx, senderTransactions ...*tempotx.Tx) (map[string]any, error) {
	callObject := map[string]any{
		"accessList":           accessListCallObject(tx.AccessList),
		"calls":                callsCallObject(tx.Calls),
		"chainId":              hexBig(tx.ChainID),
		"from":                 tx.From.Hex(),
		"gas":                  hexutil.EncodeUint64(tx.Gas),
		"maxFeePerGas":         hexBig(tx.MaxFeePerGas),
		"maxPriorityFeePerGas": hexBig(tx.MaxPriorityFeePerGas),
		"nonce":                hexutil.EncodeUint64(tx.Nonce),
	}
	// A simulation-only gas adjustment invalidates the original signature.
	// Recover the key from the actual sender-signed transaction, never that copy.
	senderTx := tx
	if len(senderTransactions) > 0 {
		senderTx = senderTransactions[0]
	}
	keyID, err := transactionAccessKey(senderTx)
	if err != nil {
		return nil, err
	}
	if keyID != nil {
		callObject["keyId"] = keyID.Hex()
	}
	if tx.NonceKey != nil {
		callObject["nonceKey"] = hexBig(tx.NonceKey)
	}
	if tx.ValidBefore != 0 {
		callObject["validBefore"] = hexutil.EncodeUint64(tx.ValidBefore)
	}
	if tx.ValidAfter != 0 {
		callObject["validAfter"] = hexutil.EncodeUint64(tx.ValidAfter)
	}
	if tx.FeeToken != (common.Address{}) {
		callObject["feeToken"] = tx.FeeToken.Hex()
	}
	if tx.KeyAuthorization != nil {
		keyAuthorization, err := keyAuthorizationRPC(tx.KeyAuthorization)
		if err != nil {
			return nil, err
		}
		callObject["keyAuthorization"] = keyAuthorization
	}
	return callObject, nil
}

func callsCallObject(calls []tempotx.Call) []map[string]any {
	encoded := make([]map[string]any, 0, len(calls))
	for _, call := range calls {
		entry := map[string]any{
			"data":  hexutil.Encode(call.Data),
			"value": hexBig(call.Value),
		}
		if call.To != nil {
			entry["to"] = call.To.Hex()
		}
		encoded = append(encoded, entry)
	}
	return encoded
}

func accessListCallObject(accessList tempotx.AccessList) []map[string]any {
	encoded := make([]map[string]any, 0, len(accessList))
	for _, tuple := range accessList {
		storageKeys := make([]string, 0, len(tuple.StorageKeys))
		for _, key := range tuple.StorageKeys {
			storageKeys = append(storageKeys, key.Hex())
		}
		encoded = append(encoded, map[string]any{
			"address":     tuple.Address.Hex(),
			"storageKeys": storageKeys,
		})
	}
	return encoded
}

func hexBig(value *big.Int) string {
	if value == nil {
		return hexutil.EncodeBig(big.NewInt(0))
	}
	return hexutil.EncodeBig(value)
}
