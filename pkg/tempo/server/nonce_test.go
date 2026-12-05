package chargeserver

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// As in mppx, push (hash, zone) and proof credentials are accepted only for a
// challenge that carries a per-issuance nonce; pull credentials need none.
func TestPushAndProofCredentialsNeedAChallengeNonce(t *testing.T) {
	t.Parallel()
	hash := "0x" + strings.Repeat("ab", 32)
	tests := []struct {
		kind    string
		amount  string
		payload map[string]any
	}{
		{kind: "hash", payload: map[string]any{"type": "hash", "hash": hash}},
		{kind: "zone", payload: map[string]any{"type": "zone", "hash": hash, "senderTag": "0x" + strings.Repeat("cd", 32), "zoneId": 6}},
		{kind: "proof", amount: "0", payload: map[string]any{"type": "proof", "signature": "0x" + strings.Repeat("11", 65)}},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			t.Parallel()
			request := buildRequest(t, false, nil)
			if tt.amount != "" {
				request.Amount = tt.amount
			}
			intent, err := NewIntent(IntentConfig{RPC: newMockRPC(request), Store: tempo.NewMemoryStore()})
			require.NoError(t, err)
			for _, meta := range []map[string]string{nil, {"order": "1"}} {
				challenge := mpptest.NewChallenge("secret-key", testRealm, tempo.MethodName, tempo.IntentCharge, request.Map(), mpp.WithMeta(meta))
				credential := challenge.NewCredential(tt.payload)
				_, err = intent.Validate(context.Background(), credential, request.Map())
				assert.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
				assert.ErrorContains(t, err, tt.kind+" credentials need a challenge with a nonce")
			}
		})
	}
}

func TestChallengeNonceKeys(t *testing.T) {
	t.Parallel()
	assert.False(t, hasChallengeNonce(mpp.ChallengeEcho{}))
	assert.False(t, hasChallengeNonce(mpp.ChallengeEcho{Opaque: map[string]string{"order": "1"}}))
	assert.True(t, hasChallengeNonce(mpp.ChallengeEcho{Opaque: map[string]string{challengemeta.NonceKey: "n"}}))
	assert.True(t, hasChallengeNonce(mpp.ChallengeEcho{Opaque: map[string]string{challengemeta.LegacyNonceKey: "n"}}))
}

func TestPullCredentialDoesNotNeedAChallengeNonce(t *testing.T) {
	t.Parallel()
	request := buildRequest(t, false, nil)
	intent, err := NewIntent(IntentConfig{RPC: newMockRPC(request), Store: tempo.NewMemoryStore()})
	require.NoError(t, err)
	challenge := mpptest.NewChallenge("secret-key", testRealm, tempo.MethodName, tempo.IntentCharge, request.Map())
	credential := challenge.NewCredential(map[string]any{"type": "transaction", "signature": "0x76"})
	_, err = intent.Validate(context.Background(), credential, request.Map())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "need a challenge with a nonce")
}
