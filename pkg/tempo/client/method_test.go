package chargeclient

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mppclient "github.com/tempoxyz/mpp-go/pkg/client"
	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

const (
	// testPrivateKey is the fixed payer key used in Tempo client tests.
	testPrivateKey = "0x59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"
	testCurrency   = "0x20c0000000000000000000000000000000000001"
	testRecipient  = "0x70997970c51812dc3a010c7d01b50e0d17dc79c8"
	testRealm      = "api.example.com"
)

type mockRPC struct {
	chainID     uint64
	nonce       uint64
	gasPrice    string
	estimateGas string
	sentRawTxs  []string
	sendErr     error
	wrongReply  bool
	receipt     func(context.Context, string) any
}

func (m *mockRPC) GetChainID(context.Context) (uint64, error) {
	return m.chainID, nil
}

func (m *mockRPC) GetTransactionCount(context.Context, string) (uint64, error) {
	return m.nonce, nil
}

func (m *mockRPC) SendRawTransaction(_ context.Context, serialized string) (string, error) {
	m.sentRawTxs = append(m.sentRawTxs, serialized)
	if m.wrongReply {
		return "0xdead", nil
	}
	if m.sendErr != nil {
		return "", m.sendErr
	}
	hash, err := tempotx.ComputeHash(serialized)
	return hash.Hex(), err
}

func (m *mockRPC) SendRequest(ctx context.Context, method string, params ...interface{}) (*temporpc.JSONRPCResponse, error) {
	switch method {
	case "eth_getTransactionReceipt":
		hash := params[0].(string)
		if m.receipt != nil {
			return &temporpc.JSONRPCResponse{Result: m.receipt(ctx, hash)}, nil
		}
		return &temporpc.JSONRPCResponse{Result: map[string]any{"transactionHash": hash, "status": "0x1"}}, nil
	case "eth_gasPrice":
		return &temporpc.JSONRPCResponse{Result: m.gasPrice}, nil
	case "eth_estimateGas":
		return &temporpc.JSONRPCResponse{Result: m.estimateGas}, nil
	default:
		return nil, fmt.Errorf("unexpected rpc method %q", method)
	}
}

func TestCreateCredentialScenarios(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		config         Config
		rpc            *mockRPC
		params         tempo.ChargeRequestParams
		wantErr        string
		wantBroadcasts int
	}{
		{
			name: "chain id mismatch",
			config: Config{
				ChainID: 42431,
			},
			rpc: &mockRPC{chainID: 1},
			params: tempo.ChargeRequestParams{
				Amount:    "0.50",
				Currency:  testCurrency,
				Recipient: testRecipient,
				Decimals:  6,
				ChainID:   42431,
			},
			wantErr:        "chain id mismatch",
			wantBroadcasts: 0,
		},
		{
			name: "challenge chain id conflicts with client pin",
			config: Config{
				ChainID: 42431,
			},
			rpc: &mockRPC{chainID: 42431},
			params: tempo.ChargeRequestParams{
				Amount:    "0.50",
				Currency:  testCurrency,
				Recipient: testRecipient,
				Decimals:  6,
				ChainID:   1,
			},
			wantErr:        "challenge chain id mismatch",
			wantBroadcasts: 0,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			config := tt.config
			config.PrivateKey = testPrivateKey
			config.RPC = tt.rpc

			method, err := New(config)
			if !assert.NoErrorf(t, err,
				"New() error = %v", err) {
				return
			}

			challenge := buildChallenge(t, tt.params)
			_, err = method.CreateCredential(context.Background(), challenge)
			if !assert.Falsef(t, err == nil || !strings.Contains(err.Error(), tt.wantErr),
				"CreateCredential() error = %v, want substring %q", err, tt.wantErr) {
				return
			}
			{

				got := len(tt.rpc.sentRawTxs)
				if !assert.Equalf(t, tt.wantBroadcasts, got,
					"len(tt.rpc.sentRawTxs) = %d, want %d", got, tt.wantBroadcasts) {
					return
				}
			}

		})
	}
}

func TestCreateCredentialHashWithAttributionMemo(t *testing.T) {
	t.Parallel()

	params := tempo.ChargeRequestParams{
		Amount:    "0.50",
		Currency:  testCurrency,
		Recipient: testRecipient,
		Decimals:  6,
		ChainID:   42431,
	}
	request, err := tempo.NormalizeChargeRequest(params)
	if !assert.NoErrorf(t, err, "NormalizeChargeRequest() error = %v", err) {
		return
	}
	rpc := &mockRPC{chainID: 42431}
	method, err := New(Config{PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil },
		ChainID:        42431,
		CredentialType: tempo.CredentialTypeHash,
		PrivateKey:     testPrivateKey,
		RPC:            rpc,
	})
	if !assert.NoErrorf(t, err, "New() error = %v", err) {
		return
	}

	challenge := buildChallenge(t, params)
	credential, err := method.CreateCredential(context.Background(), challenge)
	if !assert.NoErrorf(t, err, "CreateCredential() error = %v", err) {
		return
	}
	payload, err := tempo.ParseChargeCredentialPayload(credential.Payload)
	if !assert.NoErrorf(t, err, "ParseChargeCredentialPayload() error = %v", err) {
		return
	}
	require.Equal(t, tempo.CredentialTypeHash, payload.Type)
	require.Len(t, rpc.sentRawTxs, 1)
	hash, err := tempotx.ComputeHash(rpc.sentRawTxs[0])
	require.NoError(t, err)
	require.Equal(t, hash.Hex(), payload.Hash)
	tx, err := deserializeTestTx(rpc.sentRawTxs[0])
	if !assert.NoErrorf(t, err, "Deserialize() error = %v", err) ||
		!assert.Len(t, tx.Calls, 1) {
		return
	}
	if !assert.True(t, tempo.MatchTransferCalldata(
		hexutil.Encode(tx.Calls[0].Data), request, challenge.Realm, challenge.ID,
	), "MatchTransferCalldata() = false, want challenge-bound attribution transfer") {
		return
	}
}

func TestCreateCredentialUsesMethodDetailsMemo(t *testing.T) {
	t.Parallel()

	// A challenge with methodDetails.memo is paid by pull, whether the client
	// picks the mode or configures it.
	for _, credentialType := range []tempo.CredentialType{"", tempo.CredentialTypeTransaction} {
		t.Run("type "+string(credentialType), func(t *testing.T) {
			t.Parallel()
			rpc := &mockRPC{chainID: 42431, gasPrice: "0x1", estimateGas: "0x5208"}
			method, err := New(Config{PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil },
				ChainID:        42431,
				CredentialType: credentialType,
				PrivateKey:     testPrivateKey,
				RPC:            rpc,
			})
			require.NoError(t, err)

			// The server's memo replaces the attribution memo.
			memo := "0x" + strings.Repeat("ab", 32)
			challenge := buildChallenge(t, tempo.ChargeRequestParams{
				Amount:    "0.50",
				Currency:  testCurrency,
				Recipient: testRecipient,
				Decimals:  6,
				ChainID:   42431,
				Memo:      "0x" + strings.Repeat("AB", 32),
			})
			credential, err := method.CreateCredential(context.Background(), challenge)
			require.NoError(t, err)
			assert.Equal(t, string(tempo.CredentialTypeTransaction), credential.Payload["type"])
			assert.Empty(t, rpc.sentRawTxs)
			tx, err := deserializeTestTx(credential.Payload["signature"].(string))
			require.NoError(t, err)
			require.Len(t, tx.Calls, 1)
			data := tx.Calls[0].Data
			require.Len(t, data, tempo.TransferWithMemoCalldataLength)
			assert.Equal(t, tempo.TransferWithMemoSelector, hexutil.Encode(data[:4])[2:])
			assert.Equal(t, memo, hexutil.Encode(data[68:100]))
		})
	}
}

// Servers refuse hash credentials for a challenge with methodDetails.memo,
// so the client never broadcasts a payment for one, and skips an offer that
// takes only push.
func TestMethodDetailsMemoNeverPushes(t *testing.T) {
	t.Parallel()

	memoChallenge := func(modes ...tempo.ChargeMode) *mpp.Challenge {
		return buildChallenge(t, tempo.ChargeRequestParams{
			Amount:         "0.50",
			Currency:       testCurrency,
			Recipient:      testRecipient,
			Decimals:       6,
			ChainID:        42431,
			Memo:           "0x" + strings.Repeat("ab", 32),
			SupportedModes: modes,
		})
	}
	newMethod := func(credentialType tempo.CredentialType) (*Method, *mockRPC) {
		rpc := &mockRPC{chainID: 42431, gasPrice: "0x1", estimateGas: "0x5208"}
		method, err := New(Config{PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil },
			ChainID:        42431,
			CredentialType: credentialType,
			PrivateKey:     testPrivateKey,
			RPC:            rpc,
		})
		require.NoError(t, err)
		return method, rpc
	}

	for name, tt := range map[string]struct {
		credentialType tempo.CredentialType
		modes          []tempo.ChargeMode
		err            string
	}{
		"explicit hash":         {tempo.CredentialTypeHash, nil, "hash (push) credentials are not supported for a challenge with methodDetails.memo"},
		"explicit hash on push": {tempo.CredentialTypeHash, []tempo.ChargeMode{tempo.ChargeModePush}, "hash (push) credentials are not supported for a challenge with methodDetails.memo"},
		"push only":             {"", []tempo.ChargeMode{tempo.ChargeModePush}, "does not allow pull mode"},
	} {
		method, rpc := newMethod(tt.credentialType)
		_, err := method.CreateCredential(context.Background(), memoChallenge(tt.modes...))
		assert.ErrorContains(t, err, tt.err, name)
		assert.Empty(t, rpc.sentRawTxs, name)
	}

	method, _ := newMethod("")
	assert.False(t, method.CanHandleChallenge(memoChallenge(tempo.ChargeModePush)))
	assert.True(t, method.CanHandleChallenge(memoChallenge(tempo.ChargeModePull)))
	assert.True(t, method.CanHandleChallenge(memoChallenge()))
}

func TestNewInfersChainIDFromRPCURL(t *testing.T) {
	t.Parallel()

	method, err := New(Config{PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil },
		PrivateKey: testPrivateKey,
		RPCURL:     tempotx.RpcUrlModerato,
	})
	if !assert.NoErrorf(t, err,
		"New() error = %v", err) {
		return
	}
	if !assert.EqualValuesf(t, tempotx.ChainIdModerato, method.chainID,
		"method.chainID = %d, want %d", method.chainID, tempotx.ChainIdModerato) {
		return
	}

}

func TestNewRejectsUnknownChainWithoutRPC(t *testing.T) {
	t.Parallel()

	_, err := New(Config{PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil }, PrivateKey: testPrivateKey, ChainID: 999999})
	if !assert.Falsef(t, err == nil || err.Error() != "tempo client: unknown chain id 999999; configure RPC or RPCURL explicitly",
		"New() error = %v, want unknown chain id error", err) {
		return
	}

}

func TestNewRejectsUnsupportedCredentialType(t *testing.T) {
	t.Parallel()

	_, err := New(Config{
		PrivateKey:     testPrivateKey,
		CredentialType: tempo.CredentialType("invalid"),
	})
	assert.EqualError(t, err, `tempo client: unsupported credential type "invalid"`)
}

func TestCreateCredentialRejectsUnknownChallengeChainWithoutRPC(t *testing.T) {
	t.Parallel()

	method, err := New(Config{PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil }, PrivateKey: testPrivateKey})
	if !assert.NoErrorf(t, err,
		"New() error = %v", err) {
		return
	}

	challenge := buildChallenge(t, tempo.ChargeRequestParams{
		Amount:    "0.50",
		Currency:  testCurrency,
		Recipient: testRecipient,
		Decimals:  6,
		ChainID:   999999,
	})
	_, err = method.CreateCredential(context.Background(), challenge)
	if !assert.Falsef(t, err == nil || !strings.Contains(err.Error(), "unknown chain id 999999"),
		"CreateCredential() error = %v, want unknown chain id error", err) {
		return
	}

}

func TestCreateCredentialRejectsWireChallengeChainConflict(t *testing.T) {
	t.Parallel()

	method, err := New(Config{
		ChainID:    42431,
		PrivateKey: testPrivateKey,
		RPC:        &mockRPC{chainID: 42431},
	})
	if !assert.NoErrorf(t, err,
		"New() error = %v", err) {
		return
	}

	// Round-trip the challenge through the WWW-Authenticate header so the
	// chainId arrives the way a real client sees it (json.Number, not int64).
	issued := buildChallenge(t, tempo.ChargeRequestParams{
		Amount:    "0.50",
		Currency:  testCurrency,
		Recipient: testRecipient,
		Decimals:  6,
		ChainID:   1,
	})
	challenge, err := mpp.ParseChallenge(mpptest.FormatChallenge(issued))
	if !assert.NoErrorf(t, err,
		"ParseChallenge() error = %v", err) {
		return
	}

	_, err = method.CreateCredential(context.Background(), challenge)
	assert.ErrorContains(t, err, "challenge chain id mismatch")
}

func buildChallenge(t *testing.T, params tempo.ChargeRequestParams) *mpp.Challenge {
	t.Helper()

	request, err := tempo.NormalizeChargeRequest(params)
	if !assert.NoErrorf(t, err,
		"NormalizeChargeRequest() error = %v", err) {
		return *new(*mpp.Challenge)
	}

	return mpptest.NewChallenge(
		"secret-key",
		testRealm,
		tempo.MethodName,
		tempo.IntentCharge,
		request.Map(),
		mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)),
	)
}

func TestCreateCredentialRefusesLegacyUnicodeEscapedChallenge(t *testing.T) {
	t.Parallel()

	for _, realm := range []string{`caf\u00e9.example.com`, `merchant\u2014api.example.com`} {
		t.Run(realm, func(t *testing.T) {
			t.Parallel()

			rpc := &mockRPC{chainID: 42431, gasPrice: "0x1", estimateGas: "0x5208"}
			var policyCalls atomic.Int32
			method, err := New(Config{
				PaymentPolicy: func(context.Context, tempo.ChargeRequest) error {
					policyCalls.Add(1)
					return nil
				},
				ChainID:        42431,
				CredentialType: tempo.CredentialTypeHash,
				PrivateKey:     testPrivateKey,
				RPC:            rpc,
			})
			require.NoError(t, err)

			header := mpptest.FormatChallenge(buildChallenge(t, tempo.ChargeRequestParams{
				Amount:    "0.50",
				Currency:  testCurrency,
				Recipient: testRecipient,
				Decimals:  6,
				ChainID:   42431,
			}))
			legacyHeader := strings.Replace(header, `realm="`+testRealm+`"`, `realm="`+realm+`"`, 1)
			require.NotEqual(t, header, legacyHeader)
			challenge, err := mpp.ParseChallenge(legacyHeader)
			require.NoError(t, err)

			credential, err := method.CreateCredential(context.Background(), challenge)
			require.ErrorIs(t, err, mpp.ErrLegacyUnicodeEscapedChallenge)
			assert.Nil(t, credential)
			assert.Empty(t, rpc.sentRawTxs, "nothing may be broadcast")
			assert.Zero(t, policyCalls.Load())
		})
	}
}

func TestHashCredentialSizePreflight(t *testing.T) {
	// 9000 produces a credential above 16 KiB from a challenge that fits its own
	// limit; mppx accepts it. 60000 exceeds the 64 KiB credential limit.
	for _, size := range []int{10, 9000, 60000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			rpc := &mockRPC{chainID: 42431}
			method, err := New(Config{PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil }, ChainID: 42431, CredentialType: tempo.CredentialTypeHash, PrivateKey: testPrivateKey, RPC: rpc})
			if !assert.NoError(t, err) {
				return
			}
			challenge := buildChallenge(t, tempo.ChargeRequestParams{Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431})
			challenge.Request["_mppx_scope"] = map[string]any{"query": strings.Repeat("a", size)}
			challenge.RequestB64 = ""
			if size < 60000 {
				_, err = mpp.FormatChallenge(challenge)
				if !assert.NoError(t, err) {
					return
				}
			}
			credential, err := method.CreateCredential(context.Background(), challenge)
			if size == 60000 {
				assert.Error(t, err)
				assert.Empty(t, rpc.sentRawTxs)
				return
			}
			if !assert.NoError(t, err) {
				return
			}
			assert.Len(t, rpc.sentRawTxs, 1)
			if size == 9000 {
				authorization, err := mpp.FormatCredential(credential)
				assert.NoError(t, err)
				assert.Greater(t, len(authorization), 16*1024)
			}
		})
	}
}

func TestCreateCredentialSharesInFlightSigning(t *testing.T) {
	t.Parallel()

	var policyCalls atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	method, err := New(Config{
		ChainID:    42431,
		PrivateKey: testPrivateKey,
		RPC:        &mockRPC{chainID: 42431, gasPrice: "0x1", estimateGas: "0x5208"},
		PaymentPolicy: func(context.Context, tempo.ChargeRequest) error {
			policyCalls.Add(1)
			entered <- struct{}{}
			<-release
			return nil
		},
	})
	assert.NoError(t, err)
	challenge := buildChallenge(t, tempo.ChargeRequestParams{
		Amount:    "0.50",
		Currency:  testCurrency,
		Recipient: testRecipient,
		Decimals:  6,
		ChainID:   42431,
		FeePayer:  true,
	})

	var wg sync.WaitGroup
	credentials := make([]*mpp.Credential, 2)
	errs := make([]error, 2)
	call := func(index int) {
		defer wg.Done()
		credentials[index], errs[index] = method.CreateCredential(context.Background(), challenge)
	}
	wg.Add(2)
	go call(0)
	<-entered
	go call(1)
	waitForSigningWaiters(t, method, 1)
	close(release)
	wg.Wait()

	assert.NoError(t, errs[0])
	assert.NoError(t, errs[1])
	assert.Equal(t, int32(1), policyCalls.Load())
	assert.Equal(t, credentials[0].Payload, credentials[1].Payload)
	// Each caller owns its credential's maps.
	credentials[0].Payload["type"] = "mutated"
	assert.NotEqual(t, "mutated", credentials[1].Payload["type"])

	// A settled signing is not reused: a later call signs again.
	third, err := method.CreateCredential(context.Background(), challenge)
	assert.NoError(t, err)
	assert.NotNil(t, third)
	assert.Equal(t, int32(2), policyCalls.Load())
}

// waitForSigningWaiters waits until n calls have joined an in-flight signing.
func waitForSigningWaiters(t *testing.T, method *Method, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		method.signingMu.Lock()
		defer method.signingMu.Unlock()
		for _, call := range method.signing {
			if call.waiters >= n {
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond)
}

func TestCreateCredentialRetriesWhenLeadingContextEnds(t *testing.T) {
	t.Parallel()

	var policyCalls atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	method, err := New(Config{
		ChainID:    42431,
		PrivateKey: testPrivateKey,
		RPC:        &mockRPC{chainID: 42431, gasPrice: "0x1", estimateGas: "0x5208"},
		PaymentPolicy: func(ctx context.Context, _ tempo.ChargeRequest) error {
			policyCalls.Add(1)
			entered <- struct{}{}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	require.NoError(t, err)
	challenge := buildChallenge(t, tempo.ChargeRequestParams{
		Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431, FeePayer: true,
	})

	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := method.CreateCredential(leaderCtx, challenge)
		leaderErr <- err
	}()
	<-entered
	waiterResult := make(chan error, 1)
	go func() {
		credential, err := method.CreateCredential(context.Background(), challenge)
		if err == nil && credential == nil {
			err = errors.New("nil credential")
		}
		waiterResult <- err
	}()
	waitForSigningWaiters(t, method, 1)
	cancel()
	assert.ErrorIs(t, <-leaderErr, context.Canceled)
	// The waiter signs again under its own live context.
	<-entered
	close(release)
	assert.NoError(t, <-waiterResult)
	assert.Equal(t, int32(2), policyCalls.Load())
}

func TestCreateCredentialWaitersFailWhenSigningPanics(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	method, err := New(Config{
		ChainID:    42431,
		PrivateKey: testPrivateKey,
		RPC:        &mockRPC{chainID: 42431, gasPrice: "0x1", estimateGas: "0x5208"},
		PaymentPolicy: func(context.Context, tempo.ChargeRequest) error {
			entered <- struct{}{}
			<-release
			panic("policy exploded")
		},
	})
	require.NoError(t, err)
	challenge := buildChallenge(t, tempo.ChargeRequestParams{
		Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431, FeePayer: true,
	})

	leaderPanic := make(chan any, 1)
	go func() {
		defer func() { leaderPanic <- recover() }()
		_, _ = method.CreateCredential(context.Background(), challenge)
	}()
	<-entered
	waiterErr := make(chan error, 1)
	go func() {
		_, err := method.CreateCredential(context.Background(), challenge)
		waiterErr <- err
	}()
	waitForSigningWaiters(t, method, 1)
	close(release)
	assert.Equal(t, "policy exploded", <-leaderPanic)
	assert.ErrorIs(t, <-waiterErr, errSigningPanicked)
}

func TestCreateCredentialDoesNotShareAcrossDifferentChallenges(t *testing.T) {
	t.Parallel()

	var policyCalls atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	method, err := New(Config{
		ChainID:    42431,
		PrivateKey: testPrivateKey,
		RPC:        &mockRPC{chainID: 42431, gasPrice: "0x1", estimateGas: "0x5208"},
		PaymentPolicy: func(context.Context, tempo.ChargeRequest) error {
			policyCalls.Add(1)
			entered <- struct{}{}
			<-release
			return nil
		},
	})
	require.NoError(t, err)
	params := tempo.ChargeRequestParams{
		Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431, FeePayer: true,
	}
	first := buildChallenge(t, params)
	params.Amount = "0.75"
	second := buildChallenge(t, params)
	// Same ID and realm, different request: must not join the first signing.
	second.ID, second.Realm = first.ID, first.Realm

	var wg sync.WaitGroup
	wg.Add(2)
	for _, challenge := range []*mpp.Challenge{first, second} {
		go func() {
			defer wg.Done()
			_, err := method.CreateCredential(context.Background(), challenge)
			assert.NoError(t, err)
		}()
	}
	<-entered
	<-entered
	close(release)
	wg.Wait()
	assert.Equal(t, int32(2), policyCalls.Load())
}

// A sponsored charge is paid only with a transaction credential
// (req-tempo-charge-031): the client refuses to push for one, whether
// Config.CredentialType asks for hash or the challenge allows only push, and
// broadcasts nothing.
func TestCreateCredentialRefusesPushOnSponsoredChallenge(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name           string
		credentialType tempo.CredentialType
		modes          []tempo.ChargeMode
		wantErr        string
	}{
		{name: "configured hash", credentialType: tempo.CredentialTypeHash, wantErr: "hash (push) credentials are not supported for a challenge with methodDetails.feePayer"},
		{name: "push only", modes: []tempo.ChargeMode{tempo.ChargeModePush}, wantErr: "challenge sets methodDetails.feePayer but does not allow pull mode"},
		{name: "configured hash and push only", credentialType: tempo.CredentialTypeHash, modes: []tempo.ChargeMode{tempo.ChargeModePush}, wantErr: "hash (push) credentials are not supported for a challenge with methodDetails.feePayer"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rpc := &mockRPC{chainID: 42431}
			method, err := New(Config{
				PaymentPolicy:  func(context.Context, tempo.ChargeRequest) error { return nil },
				ChainID:        42431,
				CredentialType: tt.credentialType,
				PrivateKey:     testPrivateKey,
				RPC:            rpc,
			})
			require.NoError(t, err)
			challenge := buildChallenge(t, tempo.ChargeRequestParams{
				Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431, FeePayer: true, SupportedModes: tt.modes,
			})
			_, err = method.CreateCredential(context.Background(), challenge)
			require.ErrorContains(t, err, tt.wantErr)
			assert.Empty(t, rpc.sentRawTxs)
		})
	}
}

// A transport offered a sponsored push-only challenge skips it for another
// offer, since it can't be paid (req-tempo-charge-031).
func TestCanHandleChallengeSkipsSponsoredPushOnlyChallenge(t *testing.T) {
	t.Parallel()

	method, err := New(Config{ChainID: 42431, PrivateKey: testPrivateKey, RPC: &mockRPC{chainID: 42431}})
	require.NoError(t, err)
	sponsored := func(modes ...tempo.ChargeMode) *mpp.Challenge {
		return buildChallenge(t, tempo.ChargeRequestParams{
			Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431, FeePayer: true, SupportedModes: modes,
		})
	}
	assert.False(t, method.CanHandleChallenge(sponsored(tempo.ChargeModePush)))
	assert.True(t, method.CanHandleChallenge(sponsored(tempo.ChargeModePush, tempo.ChargeModePull)))
	assert.True(t, method.CanHandleChallenge(sponsored()))

	// A client configured to push skips every sponsored offer it would push.
	hash, err := New(Config{ChainID: 42431, PrivateKey: testPrivateKey, RPC: &mockRPC{chainID: 42431}, CredentialType: tempo.CredentialTypeHash})
	require.NoError(t, err)
	assert.False(t, hash.CanHandleChallenge(sponsored(tempo.ChargeModePush, tempo.ChargeModePull)))
	assert.False(t, hash.CanHandleChallenge(sponsored()))
}

// A Zone client keeps a sponsored push-only offer it pays from the Zone,
// which uses no fee payer.
func TestCanHandleChallengeKeepsSponsoredZoneChallenge(t *testing.T) {
	t.Parallel()

	method, _ := newZoneMethod(t, &zoneTestRPC{mode: "ok"}, zoneTestChainID, nil)
	challenge := zoneTermsChallenge(t, time.Now().Add(5*time.Minute), "first", func(p *tempo.ChargeRequestParams) {
		p.FeePayer = true
		p.SupportedModes = []tempo.ChargeMode{tempo.ChargeModePush}
	})
	assert.True(t, method.CanHandleChallenge(challenge))

	// One that expires before a new withdrawal can settle, and too soon to
	// sponsor, is left for another offer.
	soon := zoneTermsChallenge(t, time.Now().Add(5*time.Second), "soon", func(p *tempo.ChargeRequestParams) {
		p.FeePayer = true
	})
	assert.False(t, method.CanHandleChallenge(soon))
}

// Without a configured CredentialType the client pulls, and pushes when the
// challenge's supportedModes allows only push (mppx picks supportedModes[0]).
func TestCreateCredentialFollowsSupportedModes(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name  string
		modes []tempo.ChargeMode
		want  tempo.CredentialType
	}{
		{name: "unset pulls", want: tempo.CredentialTypeTransaction},
		{name: "pull and push pulls", modes: []tempo.ChargeMode{tempo.ChargeModePush, tempo.ChargeModePull}, want: tempo.CredentialTypeTransaction},
		{name: "push only pushes", modes: []tempo.ChargeMode{tempo.ChargeModePush}, want: tempo.CredentialTypeHash},
		{name: "pull only pulls", modes: []tempo.ChargeMode{tempo.ChargeModePull}, want: tempo.CredentialTypeTransaction},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rpc := &mockRPC{chainID: 42431}
			method, err := New(Config{
				PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil },
				ChainID:       42431,
				PrivateKey:    testPrivateKey,
				RPC:           rpc,
			})
			require.NoError(t, err)
			challenge := buildChallenge(t, tempo.ChargeRequestParams{
				Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431, SupportedModes: tt.modes,
			})
			credential, err := method.CreateCredential(context.Background(), challenge)
			require.NoError(t, err)
			assert.Equal(t, string(tt.want), credential.Payload["type"])
		})
	}

	// An explicit mode the challenge does not support fails before paying.
	rpc := &mockRPC{chainID: 42431}
	method, err := New(Config{
		PaymentPolicy:  func(context.Context, tempo.ChargeRequest) error { return nil },
		ChainID:        42431,
		CredentialType: tempo.CredentialTypeTransaction,
		PrivateKey:     testPrivateKey,
		RPC:            rpc,
	})
	require.NoError(t, err)
	challenge := buildChallenge(t, tempo.ChargeRequestParams{
		Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431,
		SupportedModes: []tempo.ChargeMode{tempo.ChargeModePush},
	})
	_, err = method.CreateCredential(context.Background(), challenge)
	require.ErrorContains(t, err, "not allowed for this challenge")
	assert.Empty(t, rpc.sentRawTxs)
}

// A configured PaymentPolicy also gates zero-amount proofs, as mppx's
// assertChallengePolicy does, against the chain the RPC verified.
func TestCreateCredentialProofHonoursPaymentPolicy(t *testing.T) {
	t.Parallel()

	challenge := buildChallenge(t, tempo.ChargeRequestParams{
		Amount: "0", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431,
	})
	for _, tt := range []struct {
		name    string
		policy  func(context.Context, tempo.ChargeRequest) error
		wantErr string
	}{
		{name: "no policy signs"},
		{name: "allowed chain signs", policy: AllowChainIDs(42431)},
		{name: "other chain refused", policy: AllowChainIDs(tempo.ChainIDMainnet), wantErr: "payment rejected by policy"},
		{name: "other currency refused", policy: MaxAmount(tempo.OUSDAddress, "1", 6), wantErr: "payment rejected by policy"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			method, err := New(Config{PrivateKey: testPrivateKey, RPC: &mockRPC{chainID: 42431}, PaymentPolicy: tt.policy})
			require.NoError(t, err)
			credential, err := method.CreateCredential(context.Background(), challenge)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, string(tempo.CredentialTypeProof), credential.Payload["type"])
		})
	}
}

// A policy rejection names the policy once and gives the amount in display
// and base units.
func TestCreateCredentialPolicyErrorText(t *testing.T) {
	t.Parallel()

	challenge := buildChallenge(t, tempo.ChargeRequestParams{
		Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431,
	})
	overBudget := errors.New("over budget")
	for _, tt := range []struct {
		name     string
		policy   PaymentPolicy
		want     string
		sentinel bool
	}{
		{
			name:     "MaxAmount",
			policy:   MaxAmount(testCurrency, "0.05", 6),
			want:     "tempo client: payment rejected by policy: amount 0.5 (500000 base units) exceeds MaxAmount 0.05 (50000 base units)",
			sentinel: true,
		},
		{
			name:     "MaxAtomicAmount",
			policy:   MaxAtomicAmount(testCurrency, big.NewInt(50_000)),
			want:     "tempo client: payment rejected by policy: amount 500000 base units exceeds MaxAtomicAmount 50000",
			sentinel: true,
		},
		{
			name:   "custom",
			policy: func(context.Context, tempo.ChargeRequest) error { return overBudget },
			want:   "tempo client: payment rejected by policy: over budget",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rpc := &mockRPC{chainID: 42431}
			method, err := New(Config{PrivateKey: testPrivateKey, RPC: rpc, PaymentPolicy: tt.policy})
			require.NoError(t, err)
			_, err = method.CreateCredential(context.Background(), challenge)
			require.EqualError(t, err, tt.want)
			assert.Equal(t, tt.sentinel, errors.Is(err, ErrPaymentPolicy))
			if !tt.sentinel {
				require.ErrorIs(t, err, overBudget)
			}
			assert.Empty(t, rpc.sentRawTxs)
		})
	}
}

func TestPushConfirmationWindow(t *testing.T) {
	t.Parallel()
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late_receipt=%t", late), func(t *testing.T) {
			now := time.Now()
			rpc := &mockRPC{chainID: 42431, receipt: func(ctx context.Context, hash string) any {
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				require.LessOrEqual(t, time.Until(deadline), 15*time.Second)
				now = now.Add(5*time.Minute + time.Millisecond)
				return map[string]any{"transactionHash": hash, "status": "0x1"}
			}}
			m, err := New(Config{PrivateKey: testPrivateKey, ChainID: 42431, CredentialType: tempo.CredentialTypeHash, RPC: rpc, PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil }})
			require.NoError(t, err)
			m.now = func() time.Time { return now }
			ch := buildChallenge(t, tempo.ChargeRequestParams{Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431})
			if !late {
				ch.Expires = now.Add(time.Second).Format(time.RFC3339Nano)
				require.False(t, m.CanHandleChallenge(ch))
			}
			cred, err := m.CreateCredential(t.Context(), ch)
			if !late {
				require.Nil(t, cred)
				require.Empty(t, rpc.sentRawTxs)
				require.ErrorContains(t, err, "expires too soon")
				return
			}
			require.Len(t, rpc.sentRawTxs, 1)
			require.NoError(t, err)
			require.NotNil(t, cred)
			hash, hashErr := tempotx.ComputeHash(rpc.sentRawTxs[0])
			require.NoError(t, hashErr)
			require.Equal(t, hash.Hex(), cred.Payload["hash"])
		})
	}
}

func TestPushBudget(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"short deadline", "short offer", "short but usable deadline", "no expiry"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			if scenario != "short offer" && scenario != "no expiry" {
				timeout := 10 * time.Second
				if scenario == "short deadline" {
					timeout = time.Second
				}
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			rpc := &mockRPC{chainID: 42431, receipt: func(lookup context.Context, hash string) any {
				deadline, ok := lookup.Deadline()
				require.True(t, ok)
				require.LessOrEqual(t, time.Until(deadline), 2*time.Second)
				return map[string]any{"transactionHash": hash, "status": "0x1"}
			}}
			m, err := New(Config{PrivateKey: testPrivateKey, ChainID: 42431, CredentialType: tempo.CredentialTypeHash, RPC: rpc, PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil }})
			require.NoError(t, err)
			ch := buildChallenge(t, tempo.ChargeRequestParams{Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431})
			if scenario == "short offer" {
				ch.Expires = time.Now().Add(10 * time.Second).Format(time.RFC3339Nano)
			}
			if scenario == "no expiry" {
				ch.Expires = ""
			}
			require.True(t, m.CanHandleChallenge(ch))
			cred, err := m.CreateCredential(ctx, ch)
			if scenario == "short deadline" {
				require.Empty(t, rpc.sentRawTxs)
				require.ErrorContains(t, err, "deadline")
				require.Nil(t, cred)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, cred)
			require.Len(t, rpc.sentRawTxs, 1)
			tx, err := deserializeTestTx(rpc.sentRawTxs[0])
			require.NoError(t, err)
			limit := 9 * time.Second
			if scenario == "no expiry" {
				limit = 15 * time.Second
			}
			require.Greater(t, tx.ValidBefore, uint64(time.Now().Unix()))
			require.LessOrEqual(t, tx.ValidBefore, uint64(time.Now().Add(limit).Unix()))
			require.Contains(t, []string{"1b", "1c"}, rpc.sentRawTxs[0][len(rpc.sentRawTxs[0])-2:])
		})
	}
}

func TestPushReceipt(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"pending then included", "stalled then included", "incomplete then included", "reverted", "wrong hash", "invalid status", "canceled", "disconnected", "refused", "lost reply then included", "wrong reply then included"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reads := 0
			rpc := &mockRPC{chainID: 42431}
			rpc.receipt = func(lookup context.Context, hash string) any {
				reads++
				status := "0x1"
				switch scenario {
				case "stalled then included":
					if reads == 1 {
						<-lookup.Done()
						return nil
					}
					deadline, ok := lookup.Deadline()
					require.True(t, ok)
					require.Greater(t, time.Until(deadline), 2*time.Second)
					if reads == 2 {
						require.LessOrEqual(t, time.Until(deadline), 4*time.Second)
						<-lookup.Done()
						return nil
					}
				case "incomplete then included":
					if reads == 1 {
						return map[string]any{"transactionHash": hash}
					}
				case "pending then included":
					if reads == 1 {
						return nil
					}
				case "reverted":
					status = "0x0"
				case "invalid status":
					if reads == 2 {
						cancel()
					}
					status = "0x2"
				case "wrong hash":
					if reads == 2 {
						cancel()
					}
					hash = "0x" + strings.Repeat("0", 64)
				case "lost reply then included", "wrong reply then included":
					signed, hashErr := tempotx.ComputeHash(rpc.sentRawTxs[0])
					require.NoError(t, hashErr)
					require.Equal(t, signed.Hex(), hash)
					if reads == 1 {
						return nil
					}
				case "canceled", "disconnected", "refused":
					cancel()
					return nil
				}
				return map[string]any{"transactionHash": hash, "status": status}
			}
			switch scenario {
			case "wrong reply then included":
				rpc.wrongReply = true
			case "disconnected", "lost reply then included":
				rpc.sendErr = errors.New("connection reset")
			case "refused":
				rpc.sendErr = &temporpc.JSONRPCError{Code: -32000, Message: "insufficient funds"}
			}
			m, err := New(Config{PrivateKey: testPrivateKey, ChainID: 42431, CredentialType: tempo.CredentialTypeHash, RPC: rpc, PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil }})
			require.NoError(t, err)
			ch := buildChallenge(t, tempo.ChargeRequestParams{Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431})
			cred, err := m.CreateCredential(ctx, ch)
			require.Len(t, rpc.sentRawTxs, 1)
			if rpc.sendErr != nil && !strings.HasSuffix(scenario, "then included") {
				var unknown *mppclient.PaymentOutcomeUnknownError
				require.ErrorAs(t, err, &unknown)
				require.ErrorIs(t, err, rpc.sendErr)
				hash, hashErr := tempotx.ComputeHash(rpc.sentRawTxs[0])
				require.NoError(t, hashErr)
				require.ErrorContains(t, err, hash.Hex())
				require.Equal(t, hash.Hex(), unknown.TransactionHash)
			}
			if strings.HasSuffix(scenario, "then included") {
				require.NoError(t, err)
				require.NotNil(t, cred)
				if scenario == "stalled then included" {
					require.Equal(t, 3, reads)
				} else {
					require.Equal(t, 2, reads)
				}
			} else {
				require.Error(t, err)
				require.Nil(t, cred)
			}
		})
	}
}

func TestCanceledPushDoesNotRebroadcastForWaiter(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	submitted := make(chan struct{}, 1)
	rpc := &mockRPC{chainID: 42431, receipt: func(ctx context.Context, _ string) any {
		submitted <- struct{}{}
		<-ctx.Done()
		return nil
	}}
	m, err := New(Config{PrivateKey: testPrivateKey, ChainID: 42431, CredentialType: tempo.CredentialTypeHash, RPC: rpc, PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { return nil }})
	require.NoError(t, err)
	ch := buildChallenge(t, tempo.ChargeRequestParams{Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431})
	done := make(chan error, 2)
	pay := func(ctx context.Context) { _, err := m.CreateCredential(ctx, ch); done <- err }
	go pay(ctx)
	select {
	case <-submitted:
	case <-time.After(5 * time.Second):
		t.Fatal("no receipt lookup")
	}
	go pay(t.Context())
	waitForSigningWaiters(t, m, 1)
	cancel()
	for range 2 {
		var unknown *mppclient.PaymentOutcomeUnknownError
		err := <-done
		require.ErrorAs(t, err, &unknown)
		require.ErrorIs(t, err, context.Canceled)
		require.NotEmpty(t, unknown.TransactionHash)
		require.Nil(t, unknown.Credential)
	}
	require.Len(t, rpc.sentRawTxs, 1)
}

func TestShortDeadlineDoesNotRefusePushForLiveWaiter(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	rpc := &mockRPC{chainID: 42431}
	m, err := New(Config{PrivateKey: testPrivateKey, ChainID: 42431, CredentialType: tempo.CredentialTypeHash, RPC: rpc, PaymentPolicy: func(context.Context, tempo.ChargeRequest) error { entered <- struct{}{}; <-release; return nil }})
	require.NoError(t, err)
	ch := buildChallenge(t, tempo.ChargeRequestParams{Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6, ChainID: 42431})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	leader, waiter := make(chan error, 1), make(chan error, 1)
	go func() { _, err := m.CreateCredential(ctx, ch); leader <- err }()
	<-entered
	go func() { _, err := m.CreateCredential(t.Context(), ch); waiter <- err }()
	waitForSigningWaiters(t, m, 1)
	close(release)
	require.ErrorContains(t, <-leader, "deadline")
	require.NoError(t, <-waiter)
	require.Len(t, rpc.sentRawTxs, 1)
}

func TestPushRejectsRoundedShortWindow(t *testing.T) {
	now := time.Now().Truncate(time.Second).Add(990 * time.Millisecond)
	m := &Method{now: func() time.Time { return now }}
	_, err := m.pushWindow(now.Add(2105 * time.Millisecond).Format(time.RFC3339Nano))
	require.Error(t, err)
}
