package chargeserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// expiringRecordingStore records the deadline of the verifier's replay
// claims: in expiries for claims that lapse, and in forever for claims kept
// until neverExpires. Broadcast records, which a Put with a TTL makes expire
// with their challenge and which are deleted once their transaction settles,
// are recorded separately.
type expiringRecordingStore struct {
	*tempo.MemoryStore
	expiries          map[string]time.Time
	forever           []string
	broadcastExpiries map[string]time.Time
}

func (s *expiringRecordingStore) TryClaim(ctx context.Context, key string, expires time.Time, owner ...string) (bool, error) {
	if expires.Equal(neverExpires) {
		s.forever = append(s.forever, key)
	} else {
		s.expiries[key] = expires
	}
	return s.MemoryStore.TryClaim(ctx, key, expires, owner...)
}

func (s *expiringRecordingStore) Put(ctx context.Context, key, value string, options ...store.PutOptions) error {
	if strings.HasPrefix(key, tempo.ReplayKeyPrefix+"broadcast:") && len(options) == 1 {
		if s.broadcastExpiries == nil {
			s.broadcastExpiries = map[string]time.Time{}
		}
		s.broadcastExpiries[key] = time.Now().Add(options[0].TTL)
	}
	return s.MemoryStore.Put(ctx, key, value, options...)
}

func TestReplayClaimsExpireAfterChallenge(t *testing.T) {
	for _, feePayer := range []bool{false, true} {
		t.Run(map[bool]string{false: "transaction", true: "sponsored"}[feePayer], func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, feePayer, nil)
			rpc := newMockRPC(request)
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			store := &expiringRecordingStore{MemoryStore: tempo.NewMemoryStore(), expiries: map[string]time.Time{}}
			config := IntentConfig{Store: store, RPC: rpc, ExpireReplayKeys: true}
			if feePayer {
				config.FeePayerPrivateKey = feePayerKey
			}
			intent, err := NewIntent(config)
			require.NoError(t, err)

			receipt, err := intent.Verify(ctx, credential, request.Map())
			require.NoError(t, err)

			challengeExpires, err := parseExpires(credential.Challenge.Expires)
			require.NoError(t, err)
			want := challengeExpires.Add(replayClaimExpiryGrace)
			hashKey := tempo.ChargeStoreKey(receipt.Reference)
			require.Contains(t, store.expiries, hashKey)
			if feePayer {
				assert.Len(t, store.expiries, 2, "sponsored transaction and hash claims")
			} else {
				assert.Len(t, store.expiries, 1)
			}
			for key, expiresAt := range store.expiries {
				assert.Truef(t, expiresAt.Equal(want), "%s expires at %s, want %s", key, expiresAt, want)
			}
			// The broadcast records expire with the challenge and are
			// removed once the payment settled.
			if feePayer {
				assert.Len(t, store.broadcastExpiries, 2, "broadcast and sponsored broadcast records")
			} else {
				assert.Len(t, store.broadcastExpiries, 1)
			}
			for key, expiresAt := range store.broadcastExpiries {
				assert.WithinDurationf(t, want, expiresAt, 2*time.Second, "%s expires at %s, want %s", key, expiresAt, want)
				_, exists, err := store.Get(ctx, key)
				require.NoError(t, err)
				assert.Falsef(t, exists, "%s is kept after settlement", key)
			}

			_, err = intent.Verify(ctx, credential, request.Map())
			assert.ErrorContains(t, err, "already used")
		})
	}
}

func TestReplayClaimsPersistByDefault(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	store := &expiringRecordingStore{MemoryStore: tempo.NewMemoryStore(), expiries: map[string]time.Time{}}
	method, err := New(Config{Store: store, RPC: rpc})
	require.NoError(t, err)

	receipt, err := method.intent.Verify(ctx, credential, request.Map())
	require.NoError(t, err)

	// Without ExpireReplayKeys the verifier never lets a claim lapse: Verify
	// called directly trusts the credential's echoed expiry, so its keys must
	// outlive any expiry.
	assert.Empty(t, store.expiries)
	assert.Equal(t, []string{tempo.ChargeStoreKey(receipt.Reference)}, store.forever)
	assert.Empty(t, store.broadcastExpiries)
	_, exists, err := store.Get(ctx, tempo.ChargeStoreKey(receipt.Reference))
	require.NoError(t, err)
	assert.True(t, exists)
}

func TestTempoChargeRequiresReleaseClaimWithTryClaim(t *testing.T) {
	_, err := NewIntent(IntentConfig{Store: claimOnlyStore{newRecordingStore()}})
	require.ErrorContains(t, err, "atomic ReleaseClaim support")
	_, err = New(Config{Store: claimOnlyStore{newRecordingStore()}, Recipient: testRecipient, Currencies: []string{testCurrency}})
	require.ErrorContains(t, err, "atomic ReleaseClaim support")

	// A store without Update cannot claim replay keys.
	_, err = NewIntent(IntentConfig{Store: baseOnlyStore{tempo.NewMemoryStore()}})
	require.ErrorContains(t, err, "must implement tempo.AtomicStore")
	_, err = New(Config{Store: baseOnlyStore{tempo.NewMemoryStore()}, Recipient: testRecipient, Currencies: []string{testCurrency}})
	require.ErrorContains(t, err, "must implement tempo.AtomicStore")

	// A store with only Update claims and releases through it.
	intent, err := NewIntent(IntentConfig{Store: updateOnlyStore{tempo.NewMemoryStore()}, ExpireReplayKeys: true})
	require.NoError(t, err)
	assert.True(t, intent.expireReplayKeys)
}

// claimOnlyStore has a TryClaim fast path but no ReleaseClaim.
type claimOnlyStore struct{ s *recordingStore }

func (c claimOnlyStore) Get(ctx context.Context, key string) (string, bool, error) {
	return c.s.Get(ctx, key)
}
func (c claimOnlyStore) Put(ctx context.Context, key, value string, options ...store.PutOptions) error {
	return c.s.Put(ctx, key, value, options...)
}
func (c claimOnlyStore) Delete(ctx context.Context, key string) error { return c.s.Delete(ctx, key) }
func (c claimOnlyStore) Update(ctx context.Context, key string, fn store.UpdateFunc) (any, error) {
	return c.s.Update(ctx, key, fn)
}
func (c claimOnlyStore) TryClaim(ctx context.Context, key string, expires time.Time, owner ...string) (bool, error) {
	return c.s.TryClaim(ctx, key, expires, owner...)
}

// baseOnlyStore is a custom store with only store.Store's methods.
type baseOnlyStore struct{ s *tempo.MemoryStore }

func (b baseOnlyStore) Get(ctx context.Context, key string) (string, bool, error) {
	return b.s.Get(ctx, key)
}
func (b baseOnlyStore) Put(ctx context.Context, key, value string, options ...store.PutOptions) error {
	return b.s.Put(ctx, key, value, options...)
}
func (b baseOnlyStore) Delete(ctx context.Context, key string) error { return b.s.Delete(ctx, key) }

// updateOnlyStore is a custom store with only store.AtomicStore's methods.
type updateOnlyStore struct{ s *tempo.MemoryStore }

func (u updateOnlyStore) Get(ctx context.Context, key string) (string, bool, error) {
	return u.s.Get(ctx, key)
}
func (u updateOnlyStore) Put(ctx context.Context, key, value string, options ...store.PutOptions) error {
	return u.s.Put(ctx, key, value, options...)
}
func (u updateOnlyStore) Delete(ctx context.Context, key string) error { return u.s.Delete(ctx, key) }
func (u updateOnlyStore) Update(ctx context.Context, key string, fn store.UpdateFunc) (any, error) {
	return u.s.Update(ctx, key, fn)
}

func TestReplayClaimExpiryRequiresChallengeExpiry(t *testing.T) {
	_, ok := replayClaimExpiry(nil)
	assert.False(t, ok)
	credential := &mpp.Credential{}
	_, ok = replayClaimExpiry(credential)
	assert.False(t, ok)
	credential.Challenge.Expires = "not a time"
	_, ok = replayClaimExpiry(credential)
	assert.False(t, ok)
	credential.Challenge.Expires = "2030-01-01T00:00:00Z"
	expiresAt, ok := replayClaimExpiry(credential)
	require.True(t, ok)
	assert.Equal(t, time.Date(2030, 1, 1, 0, 10, 0, 0, time.UTC), expiresAt.UTC())
}
