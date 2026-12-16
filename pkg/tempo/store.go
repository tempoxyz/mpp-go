package tempo

import (
	"strings"

	"github.com/tempoxyz/mpp-go/pkg/store"
)

// Store is the replay-protection contract used by the Tempo charge verifier.
// It is an alias of store.Store, the key-value store every payment method
// shares; see package github.com/tempoxyz/mpp-go/pkg/store for the full
// interface (Put with store.PutOptions, AtomicStore, TryClaim and
// ReleaseClaim).
type Store = store.Store

// ExpiringStore is an alias of store.ExpiringStore: an optional extension of
// Store for replay keys that only need to outlive the credential they
// protect. The Tempo charge verifier calls PutIfAbsentUntil instead of
// PutIfAbsent only when configured with ExpireReplayKeys.
type ExpiringStore = store.ExpiringStore

// AtomicStore is an alias of store.AtomicStore: an optional extension of
// Store with an atomic Update of one key, mppx's AtomicStore.update. Its
// Change, ChangeOp, UpdateFunc and UpdateConflictError live in package store.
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
