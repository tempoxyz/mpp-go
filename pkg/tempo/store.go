package tempo

import (
	"strings"

	"github.com/tempoxyz/mpp-go/pkg/store"
)

// Store is an alias of store.Store, the key-value store every payment method
// shares (mppx's Store: Get, Put with store.PutOptions, Delete); see package
// github.com/tempoxyz/mpp-go/pkg/store.
type Store = store.Store

// AtomicStore is an alias of store.AtomicStore: Store with an atomic Update
// of one key, mppx's AtomicStore.update, which the Tempo charge verifier
// requires to claim replay keys with store.TryClaim. Its Change, ChangeOp,
// UpdateFunc and UpdateConflictError live in package store.
type AtomicStore = store.AtomicStore

// MemoryStore is an alias of store.MemoryStore, the opt-in in-process
// development store. It does not protect across processes or restarts;
// production replicas must share a persistent Store.
type MemoryStore = store.MemoryStore

// NewMemoryStore constructs an in-memory replay-protection store. It returns
// store.NewMemoryStore().
func NewMemoryStore() *MemoryStore {
	return store.NewMemoryStore()
}

// ChargeStoreKey normalizes a replay-protection key for a Tempo transaction hash.
func ChargeStoreKey(hash string) string {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if !strings.HasPrefix(hash, "0x") {
		hash = "0x" + hash
	}
	return ReplayKeyPrefix + hash
}

// ChargeSponsoredTransactionStoreKey normalizes a replay-protection key for a
// sponsored Tempo transaction awaiting co-signature, keyed by the keccak256
// hash of the verified payer and canonical sender signing payload.
func ChargeSponsoredTransactionStoreKey(hash string) string {
	return ReplayKeyPrefix + "sponsor:" + strings.ToLower(hash)
}

// ChargeProofStoreKey normalizes a replay-protection key for a Tempo proof credential.
func ChargeProofStoreKey(challengeID string) string {
	return ReplayKeyPrefix + "proof:" + challengeID
}

// ChargeZoneWithdrawalStoreKey normalizes a replay-protection key for a Zone
// withdrawal that paid a charge, keyed by the Zone's Tempo portal address and
// the withdrawal's sender tag, as mppx's mppx:charge:zone:<portal>:<senderTag>.
func ChargeZoneWithdrawalStoreKey(portal, senderTag string) string {
	return ReplayKeyPrefix + "zone:" + strings.ToLower(portal) + ":" + strings.ToLower(senderTag)
}
