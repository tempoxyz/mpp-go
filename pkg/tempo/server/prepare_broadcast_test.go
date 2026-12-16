package chargeserver

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// PrepareBroadcast receives the exact bytes then broadcast, and its failure
// stops the payment before broadcast. SimulateBeforeBroadcast false skips the
// simulations of a payer-funded transaction, never a sponsored one.
func TestPrepareBroadcastReceivesExactBroadcastBytes(t *testing.T) {
	for _, tt := range []struct {
		simulate, failPrepare, sponsored bool
	}{
		{simulate: true, sponsored: true},
		{simulate: false, sponsored: true},
		{simulate: true, failPrepare: true, sponsored: true},
		{simulate: true},
		{simulate: false},
		{simulate: false, failPrepare: true},
	} {
		t.Run(fmt.Sprintf("simulate=%t,failPrepare=%t,sponsored=%t", tt.simulate, tt.failPrepare, tt.sponsored), func(t *testing.T) {
			ctx := context.Background()
			payer, err := temposigner.NewSigner(testPrivateKey)
			require.NoError(t, err)
			request := buildRequest(t, tt.sponsored, nil)
			rpc := newMockRPC(request)
			if tt.sponsored {
				rpc = sponsoredBroadcastRPC(request, payer.Address())
			}
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
			require.NoError(t, err)
			rpc.callRequests = nil

			var prepared []string
			config := IntentConfig{
				RPC:   rpc,
				Store: tempo.NewMemoryStore(),
				PrepareBroadcast: func(_ context.Context, serialized string) error {
					prepared = append(prepared, serialized)
					if tt.failPrepare {
						return errors.New("fence write failed")
					}
					return nil
				},
				SimulateBeforeBroadcast: &tt.simulate,
			}
			if tt.sponsored {
				config.FeePayerPrivateKey = feePayerKey
			}
			intent, err := NewIntent(config)
			require.NoError(t, err)

			_, err = intent.Verify(ctx, credential, request.Map())

			require.Len(t, prepared, 1)
			// Sponsored transactions always simulate: the fee payer pays gas
			// for a revert.
			assert.Equal(t, tt.simulate || tt.sponsored, len(rpc.callRequests) > 0)
			if tt.failPrepare {
				require.ErrorContains(t, err, "fence write failed")
				assert.Empty(t, rpc.sentRawTxs)
				return
			}
			require.NoError(t, err)
			require.Len(t, rpc.sentRawTxs, 1)
			assert.Equal(t, rpc.sentRawTxs[0], prepared[0])
		})
	}
}

// Preparation runs beside the final simulation, and a failed simulation
// waits for it to settle before failing the payment.
func TestPrepareBroadcastRunsBesideFinalSimulation(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	intent, err := NewIntent(IntentConfig{RPC: rpc, Store: tempo.NewMemoryStore()})
	require.NoError(t, err)
	// Validation's own simulation passes; the final one fails only once the
	// preparation started, so neither finishes without the other running.
	validated, err := intent.validateCredential(ctx, credential, request.Map(), true)
	require.NoError(t, err)

	started := make(chan struct{})
	settled := false
	intent.prepareBroadcast = func(context.Context, string) error {
		close(started)
		time.Sleep(20 * time.Millisecond)
		settled = true
		return nil
	}
	rpc.onCall = func(...interface{}) (*temporpc.JSONRPCResponse, error) {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			return nil, errors.New("preparation did not start beside the simulation")
		}
		return temporpc.NewJSONRPCErrorResponse(1, temporpc.InvalidTransactionType, "execution reverted", nil), nil
	}

	_, err = intent.broadcastTransaction(ctx, credential, validated)
	require.ErrorContains(t, err, "transaction preflight failed")
	assert.True(t, settled, "a failed simulation waits for preparation to settle")
	assert.Empty(t, rpc.sentRawTxs)
}

// Validate is standalone validation, so it simulates even with
// SimulateBeforeBroadcast false; Broadcast then skips it.
func TestSimulateBeforeBroadcastFalseKeepsStandaloneValidationSimulation(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	rpc.callRequests = nil
	simulate := false
	intent, err := NewIntent(IntentConfig{RPC: rpc, Store: tempo.NewMemoryStore(), SimulateBeforeBroadcast: &simulate})
	require.NoError(t, err)

	_, err = intent.Validate(ctx, credential, request.Map())
	require.NoError(t, err)
	assert.Len(t, rpc.callRequests, 1)

	_, err = intent.Broadcast(ctx, credential, request.Map())
	require.NoError(t, err)
	assert.Len(t, rpc.callRequests, 1)
	assert.Len(t, rpc.sentRawTxs, 1)
}

// A reverted receipt for the final signed hash fails with verification-failed
// naming that hash.
func TestRevertedReceiptReportsRevertedTransaction(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	rpc.onSend = func(raw string) (string, map[string]any, error) {
		return mustTxHash(raw), map[string]any{"status": "0x0", "logs": []any{}}, nil
	}
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	simulate := false
	intent, err := NewIntent(IntentConfig{RPC: rpc, Store: tempo.NewMemoryStore(), SimulateBeforeBroadcast: &simulate})
	require.NoError(t, err)

	_, err = intent.Verify(ctx, credential, request.Map())
	var paymentErr *mpp.PaymentError
	require.ErrorAs(t, err, &paymentErr)
	assert.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	assert.Equal(t, "transaction reverted", paymentErr.Detail)
	require.Len(t, rpc.sentRawTxs, 1)
	assert.Equal(t, map[string]any{"revertedTransaction": mustTxHash(rpc.sentRawTxs[0])}, paymentErr.Details)
}

// A retry of this server's own earlier broadcast whose receipt reverted also
// names the reverted transaction.
func TestRecoveredRevertedReceiptReportsRevertedTransaction(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	signature, ok := credential.Payload["signature"].(string)
	require.True(t, ok)
	serialized, err := canonicalBroadcastTransaction(signature)
	require.NoError(t, err)
	hash := mustTxHash(serialized)
	rpc.receipts[hash] = map[string]any{"status": "0x0", "logs": []any{}}
	store := tempo.NewMemoryStore()
	_, err = store.PutIfAbsent(ctx, broadcastStoreKey(hash), credential.Challenge.ID)
	require.NoError(t, err)
	intent, err := NewIntent(IntentConfig{RPC: rpc, Store: store})
	require.NoError(t, err)

	_, err = intent.Verify(ctx, credential, request.Map())
	var paymentErr *mpp.PaymentError
	require.ErrorAs(t, err, &paymentErr)
	assert.Equal(t, "transaction reverted", paymentErr.Detail)
	assert.Equal(t, map[string]any{"revertedTransaction": hash}, paymentErr.Details)
	assert.Empty(t, rpc.sentRawTxs)
}

// A PrepareBroadcast hook that exits without returning (runtime.Goexit)
// fails the payment instead of blocking it.
func TestPrepareBroadcastGoexitFailsPayment(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	intent, err := NewIntent(IntentConfig{
		RPC:              rpc,
		Store:            tempo.NewMemoryStore(),
		PrepareBroadcast: func(context.Context, string) error { runtime.Goexit(); return nil },
	})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := intent.Verify(ctx, credential, request.Map())
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "PrepareBroadcast exited without returning")
	case <-time.After(10 * time.Second):
		t.Fatal("Verify blocked on a PrepareBroadcast hook that exited")
	}
	assert.Empty(t, rpc.sentRawTxs)
}

// The local broadcast options configure the Intent New builds, so they are
// refused beside a prebuilt Config.Intent.
func TestLocalBroadcastOptionsRejectedWithIntent(t *testing.T) {
	t.Parallel()
	shared, err := NewIntent(IntentConfig{RPC: newMockRPC(buildRequest(t, false, nil)), Store: tempo.NewMemoryStore()})
	require.NoError(t, err)
	simulate := true
	for _, config := range []Config{
		{PrepareBroadcast: func(context.Context, string) error { return nil }},
		{SimulateBeforeBroadcast: &simulate},
	} {
		config.Currencies = []string{testCurrency}
		config.Recipient = testRecipient
		config.ChainID = tempo.ChainIDModerato
		config.Intent = shared
		_, err := New(config)
		assert.ErrorContains(t, err, "on the IntentConfig of Config.Intent")
	}
}

// A relay broadcasts credentials itself, so the local broadcast options are
// refused with it.
func TestLocalBroadcastOptionsRejectedWithRelay(t *testing.T) {
	t.Parallel()
	simulate := false
	for _, config := range []Config{
		{PrepareBroadcast: func(context.Context, string) error { return nil }},
		{SimulateBeforeBroadcast: &simulate},
	} {
		config.Currencies = []string{testCurrency}
		config.Recipient = testRecipient
		config.ChainID = tempo.ChainIDModerato
		config.Relay = &RelayConfig{APIBaseURL: "https://relay.example.com", APIKey: "key"}
		_, err := New(config)
		assert.ErrorContains(t, err, "PrepareBroadcast and SimulateBeforeBroadcast false are not supported with Relay")
	}
	simulateOn := true
	_, err := New(Config{
		Currencies:              []string{testCurrency},
		Recipient:               testRecipient,
		ChainID:                 tempo.ChainIDModerato,
		Relay:                   &RelayConfig{APIBaseURL: "https://relay.example.com", APIKey: "key"},
		SimulateBeforeBroadcast: &simulateOn,
	})
	assert.NoError(t, err)
}
