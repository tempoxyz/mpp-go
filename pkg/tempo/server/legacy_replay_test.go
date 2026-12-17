package chargeserver

import (
	"context"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/redisstore"
)

// legacyReplayCase is a credential and the replay key, with the value, an
// earlier release's PutIfAbsent wrote for it.
type legacyReplayCase struct {
	request    tempo.ChargeRequest
	rpc        *mockRPC
	credential *mpp.Credential
	key, value string
}

func legacyReplayCases(t *testing.T) map[string]func(t *testing.T) legacyReplayCase {
	t.Helper()
	ctx := context.Background()
	return map[string]func(t *testing.T) legacyReplayCase{
		"hash": func(t *testing.T) legacyReplayCase {
			request := buildRequest(t, false, []tempo.ChargeMode{tempo.ChargeModePush})
			rpc := newMockRPC(request)
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeHash).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			hash, ok := credential.Payload["hash"].(string)
			require.True(t, ok)
			// The client sent its own transaction.
			rpc.sentRawTxs = nil
			return legacyReplayCase{request, rpc, credential, tempo.ChargeStoreKey(hash), hash}
		},
		"proof": func(t *testing.T) legacyReplayCase {
			request := buildRequest(t, false, nil)
			request.Amount = "0"
			rpc := newMockRPC(request)
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeProof).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			id := credential.Challenge.ID
			return legacyReplayCase{request, rpc, credential, tempo.ChargeProofStoreKey(id), id}
		},
		"transaction": func(t *testing.T) legacyReplayCase {
			request := buildRequest(t, false, []tempo.ChargeMode{tempo.ChargeModePull})
			rpc := newMockRPC(request)
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			signature, ok := credential.Payload["signature"].(string)
			require.True(t, ok)
			serialized, err := canonicalBroadcastTransaction(signature)
			require.NoError(t, err)
			hash, err := tempotx.ComputeHash(serialized)
			require.NoError(t, err)
			return legacyReplayCase{request, rpc, credential, tempo.ChargeStoreKey(hash.Hex()), hash.Hex()}
		},
	}
}

// A replay key an earlier release wrote with PutIfAbsent (the hash or
// challenge ID, never expiring) still refuses its credential, on the memory
// store and on Redis as SET NX wrote it.
func TestLegacyReplayKeysBlockCredentials(t *testing.T) {
	ctx := context.Background()
	for name, build := range legacyReplayCases(t) {
		for backend, open := range map[string]func(t *testing.T) (tempo.AtomicStore, func(key, value string)){
			"memory": func(t *testing.T) (tempo.AtomicStore, func(key, value string)) {
				s := tempo.NewMemoryStore()
				return s, func(key, value string) { require.NoError(t, s.Put(ctx, key, value)) }
			},
			"redis": func(t *testing.T) (tempo.AtomicStore, func(key, value string)) {
				server := miniredis.RunT(t)
				client := redis.NewClient(&redis.Options{Addr: server.Addr()})
				t.Cleanup(func() { client.Close() })
				return redisstore.New(client), func(key, value string) {
					set, err := client.SetNX(ctx, key, value, 0).Result()
					require.NoError(t, err)
					require.True(t, set)
				}
			},
		} {
			for _, expire := range []bool{false, true} {
				t.Run(name+"/"+backend+map[bool]string{false: "", true: "/ExpireReplayKeys"}[expire], func(t *testing.T) {
					c := build(t)
					replayStore, seed := open(t)
					seed(c.key, c.value)
					intent, err := NewIntent(IntentConfig{Store: replayStore, RPC: c.rpc, ExpireReplayKeys: expire})
					require.NoError(t, err)

					_, err = intent.Verify(ctx, c.credential, c.request.Map())
					require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
					assert.ErrorContains(t, err, "already used")
					assert.Empty(t, c.rpc.sentRawTxs, "a legacy key refuses the credential before any broadcast")
					claimed, err := store.TryClaim(ctx, replayStore, c.key, time.Now().Add(time.Hour))
					require.NoError(t, err)
					assert.False(t, claimed)
					value, ok, err := replayStore.Get(ctx, c.key)
					require.NoError(t, err)
					assert.True(t, ok)
					assert.Equal(t, c.value, value, "the legacy key is kept as written")
				})
			}
		}
	}
}

// A replay key an earlier release wrote with PutIfAbsentUntil (SET NX EXAT
// on Redis) refuses its credential until its deadline, and then no longer.
func TestLegacyExpiringReplayKeysBlockUntilTheirDeadline(t *testing.T) {
	ctx := context.Background()
	c := legacyReplayCases(t)["proof"](t)
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	deadline := time.Now().Add(time.Minute).Truncate(time.Second).Add(time.Second)
	require.NoError(t, client.SetArgs(ctx, c.key, c.value, redis.SetArgs{Mode: "NX", ExpireAt: deadline}).Err())
	intent, err := NewIntent(IntentConfig{Store: redisstore.New(client), RPC: c.rpc, ExpireReplayKeys: true})
	require.NoError(t, err)

	_, err = intent.Verify(ctx, c.credential, c.request.Map())
	require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
	assert.ErrorContains(t, err, "already used")

	server.FastForward(2 * time.Minute)
	_, err = intent.Verify(ctx, c.credential, c.request.Map())
	require.NoError(t, err, "a legacy key no longer blocks after its deadline")
	_, err = intent.Verify(ctx, c.credential, c.request.Map())
	require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge, "the new claim blocks a replay")
}

// Claims kept forever carry mppx's largest expiry, so mppx servers sharing
// the store read them as live.
func TestReplayClaimsWithoutExpiryUseMppxLargestExpiry(t *testing.T) {
	ctx := context.Background()
	c := legacyReplayCases(t)["proof"](t)
	replayStore := tempo.NewMemoryStore()
	intent, err := NewIntent(IntentConfig{Store: replayStore, RPC: c.rpc})
	require.NoError(t, err)
	_, err = intent.Verify(ctx, c.credential, c.request.Map())
	require.NoError(t, err)
	value, ok, err := replayStore.Get(ctx, c.key)
	require.NoError(t, err)
	require.True(t, ok)
	assert.JSONEq(t, `{"expires":8640000000000000,"type":"mppx:replay"}`, value)
}
