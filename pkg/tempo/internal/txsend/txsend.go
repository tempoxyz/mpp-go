// Package txsend classifies eth_sendRawTransaction errors for the Tempo
// client and server.
package txsend

import (
	"errors"
	"strings"

	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
)

// duplicateMarkers are the error messages with which nodes reject a
// transaction they already hold.
var duplicateMarkers = []string{"already known", "known transaction", "already imported", "alreadyknown", "expiringnoncereplay"}

// IsDuplicateSubmission reports whether eth_sendRawTransaction failed because
// the node already holds the transaction, as geth- and reth-based nodes answer
// a re-broadcast of a pending transaction, and as Tempo answers with
// ExpiringNonceReplay when an expiring-nonce transaction with this hash was
// already accepted, such as when a transport retries a send the node took.
func IsDuplicateSubmission(err error) bool {
	var rpcErr *temporpc.JSONRPCError
	if !errors.As(err, &rpcErr) {
		return false
	}
	message := strings.ToLower(rpcErr.Message)
	for _, marker := range duplicateMarkers {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// IsBroadcastRefused reports whether eth_sendRawTransaction failed with the
// node's definite rejection of the transaction: a JSON-RPC error that is not
// a duplicate of a transaction it already holds, an internal error (-32603),
// EIP-7966's timeout (code 4) or a proxy's timeout, after any of which the
// transaction may still land.
func IsBroadcastRefused(err error) bool {
	var rpcErr *temporpc.JSONRPCError
	if !errors.As(err, &rpcErr) || IsDuplicateSubmission(err) {
		return false
	}
	if rpcErr.Code == -32603 || rpcErr.Code == 4 {
		return false
	}
	message := strings.ToLower(rpcErr.Message)
	return !strings.Contains(message, "timeout") && !strings.Contains(message, "timed out")
}
