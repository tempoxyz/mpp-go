package chargeclient

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// A paid charge transfers its currency by calling that address, at the
// payer's gas cost unless sponsored. The method pays only a TIP-20 token
// address, as the Tempo charge spec requires, so a challenge cannot name a
// contract of its choosing as the call target. It refuses before the payment
// policy, any gas RPC or any broadcast, and CanHandleChallenge skips it.
func TestCreateCredentialRefusesNonTIP20Currency(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		credentialType tempo.CredentialType
		feePayer       bool
	}{
		{"hash", tempo.CredentialTypeHash, false},
		{"transaction", tempo.CredentialTypeTransaction, false},
		{"sponsored transaction", tempo.CredentialTypeTransaction, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			rpc := &countingRPC{}
			policyCalls := 0
			method, err := New(Config{
				PrivateKey:     testPrivateKey,
				RPC:            rpc,
				ChainID:        42431,
				CredentialType: test.credentialType,
				PaymentPolicy: func(context.Context, tempo.ChargeRequest) error {
					policyCalls++
					return nil
				},
			})
			require.NoError(t, err)

			challenge := buildChallenge(t, tempo.ChargeRequestParams{
				Amount: "0.50", Currency: "0x1111111111111111111111111111111111111111", Recipient: testRecipient,
				Decimals: 6, ChainID: 42431, FeePayer: test.feePayer,
			})
			assert.False(t, method.CanHandleChallenge(challenge))
			_, err = method.CreateCredential(context.Background(), challenge)
			require.ErrorIs(t, err, errNonTIP20Currency)
			assert.Zero(t, policyCalls, "the payment policy ran")
			assert.Zero(t, rpc.calls.Load(), "an RPC method was called")

			paid := buildChallenge(t, tempo.ChargeRequestParams{
				Amount: "0.50", Currency: testCurrency, Recipient: testRecipient,
				Decimals: 6, ChainID: 42431, FeePayer: test.feePayer,
			})
			assert.True(t, method.CanHandleChallenge(paid))
		})
	}
}

// countingRPC counts its calls and fails each one.
type countingRPC struct{ calls atomic.Int32 }

func (r *countingRPC) GetChainID(context.Context) (uint64, error) {
	r.calls.Add(1)
	return 0, errors.New("unexpected call")
}

func (r *countingRPC) GetTransactionCount(context.Context, string) (uint64, error) {
	r.calls.Add(1)
	return 0, errors.New("unexpected call")
}

func (r *countingRPC) SendRawTransaction(context.Context, string) (string, error) {
	r.calls.Add(1)
	return "", errors.New("unexpected call")
}

func (r *countingRPC) SendRequest(context.Context, string, ...interface{}) (*temporpc.JSONRPCResponse, error) {
	r.calls.Add(1)
	return nil, errors.New("unexpected call")
}

// A zero-amount proof calls no contract, so its currency is not checked.
func TestCanHandleProofWithAnyCurrency(t *testing.T) {
	t.Parallel()
	method, err := New(Config{PrivateKey: testPrivateKey, RPC: &mockRPC{chainID: 42431}, ChainID: 42431})
	require.NoError(t, err)
	challenge := buildChallenge(t, tempo.ChargeRequestParams{
		Amount: "0", Currency: "0x1111111111111111111111111111111111111111", Recipient: testRecipient,
		Decimals: 6, ChainID: 42431,
	})
	assert.True(t, method.CanHandleChallenge(challenge))
}
