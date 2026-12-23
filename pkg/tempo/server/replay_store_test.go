package chargeserver

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/redisstore"
)

func TestVerifierRequiresExplicitReplayStore(t *testing.T) {
	request := buildRequest(t, false, nil)
	request.Amount = "0"
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeProof).CreateCredential(context.Background(), buildChallenge(t, request))
	require.NoError(t, err)
	intent, err := NewIntent(IntentConfig{RPC: rpc})
	require.ErrorContains(t, err, "replay Store is required")
	require.Nil(t, intent)
	method, err := New(Config{RPC: rpc})
	require.ErrorContains(t, err, "replay Store is required")
	require.Nil(t, method)
	for _, unconfigured := range []*Intent{nil, {}} {
		method, err := New(Config{Intent: unconfigured})
		require.ErrorContains(t, err, "replay Store is required")
		require.Nil(t, method)
	}
	require.Empty(t, rpc.sentRawTxs)

	store := tempo.NewMemoryStore()
	first, err := NewIntent(IntentConfig{RPC: rpc, Store: store})
	require.NoError(t, err)
	second, err := NewIntent(IntentConfig{RPC: rpc, Store: store})
	require.NoError(t, err)
	_, err = first.Verify(context.Background(), credential, request.Map())
	require.NoError(t, err)
	_, err = second.Verify(context.Background(), credential, request.Map())
	require.Error(t, err, "another verifier must not accept the same proof")
}

func TestTypedNilReplayStoresRejectedBeforeChallenge(t *testing.T) {
	for _, store := range []tempo.AtomicStore{nil, (*tempo.MemoryStore)(nil), (*redisstore.Store)(nil)} {
		intent, err := NewIntent(IntentConfig{Store: store})
		require.ErrorContains(t, err, "replay Store is required")
		require.Nil(t, intent)
		for _, config := range []Config{{Store: store}, {Intent: &Intent{store: store}}} {
			method, err := New(config)
			require.ErrorContains(t, err, "replay Store is required")
			require.Nil(t, method)
		}
	}
}

// testSponsoringIntent is a test Intent with a local fee payer, whose routes
// are sponsored by default.
func testSponsoringIntent() *Intent {
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), FeePayerPrivateKey: feePayerKey})
	if err != nil {
		panic(err)
	}
	return intent
}

func testStoredIntent() *Intent {
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore()})
	if err != nil {
		panic(err)
	}
	return intent
}
