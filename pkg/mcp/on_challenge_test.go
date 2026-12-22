package mcp_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/client"
	mcpclient "github.com/tempoxyz/mpp-go/pkg/mcp/client"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

func onChallengeSession(t *testing.T, config mcpclient.Config) (*mcp.ClientSession, *testMethod) {
	t.Helper()
	method := &testMethod{}
	return connect(t, newServer(chargeHandler(newPayment(t, method))), mcpclient.Wrap(newClient(), config)), method
}

func TestOnChallengeNilPaysWithMethodCredential(t *testing.T) {
	payer := &testClientMethod{token: "valid"}
	var asked []string
	session, method := onChallengeSession(t, mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(_ context.Context, challenge *mpp.Challenge, _ func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			asked = append(asked, challenge.ID)
			return nil, nil
		},
	})

	_, err := callPremium(context.Background(), session, nil)
	require.NoError(t, err)
	assert.Len(t, asked, 1)
	assert.Len(t, payer.credentials(), 1)
	assert.NotEmpty(t, method.recorded())
}

func TestOnChallengeSendsCreatedCredentialOnce(t *testing.T) {
	payer := &testClientMethod{token: "valid"}
	session, _ := onChallengeSession(t, mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(ctx context.Context, _ *mpp.Challenge, create func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			if _, err := create(ctx); err != nil {
				return nil, err
			}
			return create(ctx)
		},
	})

	result, err := callPremium(context.Background(), session, nil)
	require.NoError(t, err)
	receipt, err := mcpclient.Receipt(result)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	assert.Len(t, payer.credentials(), 1, "the method runs once per Challenge")
}

func TestOnChallengeSendsItsOwnCredential(t *testing.T) {
	payer := &testClientMethod{token: "invalid"}
	session, _ := onChallengeSession(t, mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(_ context.Context, challenge *mpp.Challenge, _ func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			return challenge.NewCredential(map[string]any{"token": "valid"}), nil
		},
	})

	result, err := callPremium(context.Background(), session, nil)
	require.NoError(t, err)
	receipt, err := mcpclient.Receipt(result)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	assert.Empty(t, payer.credentials())
}

func TestOnChallengeDeclines(t *testing.T) {
	payer := &testClientMethod{token: "valid"}
	session, method := onChallengeSession(t, mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			return nil, mcpclient.ErrPaymentDeclined
		},
	})

	_, err := callPremium(context.Background(), session, nil)
	require.ErrorIs(t, err, mcpclient.ErrPaymentDeclined)
	assert.Empty(t, payer.credentials())
	assert.Empty(t, method.recorded())

	// Any other error before a Credential is created declines too.
	hookErr := errors.New("wallet locked")
	ctx := mcpclient.WithOnChallenge(context.Background(), func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
		return nil, hookErr
	})
	_, err = callPremium(ctx, session, nil)
	require.ErrorIs(t, err, hookErr)
	require.ErrorIs(t, err, mcpclient.ErrPaymentDeclined)
	assert.Empty(t, payer.credentials())
}

func TestOnChallengeErrorAfterCreateIsNotDecline(t *testing.T) {
	payer := &testClientMethod{token: "valid"}
	hookErr := errors.New("changed my mind")
	session, _ := onChallengeSession(t, mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(ctx context.Context, _ *mpp.Challenge, create func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			if _, err := create(ctx); err != nil {
				return nil, err
			}
			return nil, hookErr
		},
	})

	_, err := callPremium(context.Background(), session, nil)
	require.ErrorIs(t, err, hookErr)
	assert.NotErrorIs(t, err, mcpclient.ErrPaymentDeclined, "the method may already have paid")
	assert.Len(t, payer.credentials(), 1)
}

func TestOnChallengePerCallOverride(t *testing.T) {
	payer := &testClientMethod{token: "valid"}
	configured := 0
	session, _ := onChallengeSession(t, mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			configured++
			return nil, mcpclient.ErrPaymentDeclined
		},
	})
	perCall := 0
	ctx := mcpclient.WithOnChallenge(context.Background(), func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
		perCall++
		return nil, nil
	})
	_, err := callPremium(ctx, session, nil)
	require.NoError(t, err)

	// A nil per-call hook pays without asking.
	_, err = callPremium(mcpclient.WithOnChallenge(context.Background(), nil), session, nil)
	require.NoError(t, err)

	assert.Zero(t, configured)
	assert.Equal(t, 1, perCall)
	assert.Len(t, payer.credentials(), 2)
}

func TestOnChallengeTakesPrecedenceOverOnPaymentRequired(t *testing.T) {
	payer := &testClientMethod{token: "valid"}
	approvals := 0
	session, _ := onChallengeSession(t, mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			return nil, nil
		},
		//lint:ignore SA1019 the deprecated hook still runs
		OnPaymentRequired: func(context.Context, *mpp.Challenge) (bool, error) { //nolint:staticcheck // the deprecated hook still runs
			approvals++
			return false, nil
		},
	})
	_, err := callPremium(context.Background(), session, nil)
	require.NoError(t, err)
	assert.Zero(t, approvals)

	// A per-call approval hook overrides the configured OnChallenge.
	//lint:ignore SA1019 the deprecated hook still runs
	ctx := mcpclient.WithOnPaymentRequired(context.Background(), func(context.Context, *mpp.Challenge) (bool, error) { //nolint:staticcheck // the deprecated hook still runs
		approvals++
		return false, nil
	})
	_, err = callPremium(ctx, session, nil)
	require.ErrorIs(t, err, mcpclient.ErrPaymentDeclined)
	assert.Equal(t, 1, approvals)
}

func TestOnChallengeConvertsFromHTTPHook(t *testing.T) {
	var hook client.OnChallengeFunc = func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
		return nil, nil
	}
	_ = mcpclient.Config{OnChallenge: mcpclient.OnChallenge(hook)}
}

func TestOnChallengeConcurrentCreateRunsMethodOnce(t *testing.T) {
	payer := &testClientMethod{token: "valid"}
	var got [2]*mpp.Credential
	session, _ := onChallengeSession(t, mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(ctx context.Context, _ *mpp.Challenge, create func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			var wg sync.WaitGroup
			for i := range got {
				wg.Add(1)
				go func() {
					defer wg.Done()
					got[i], _ = create(ctx)
				}()
			}
			wg.Wait()
			return got[0], nil
		},
	})

	_, err := callPremium(context.Background(), session, nil)
	require.NoError(t, err)
	assert.Len(t, payer.credentials(), 1, "concurrent calls share one payment")
	require.NotNil(t, got[0])
	assert.Same(t, got[0], got[1], "a concurrent call gets the first call's Credential")
}

func TestOnChallengeErrorAfterCreateHidesDeclineAndPaymentRequired(t *testing.T) {
	payer := &testClientMethod{token: "valid"}
	required := &jsonrpc.Error{Code: mpp.MCPPaymentRequiredCode, Message: "Payment Required"}
	session, _ := onChallengeSession(t, mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(ctx context.Context, _ *mpp.Challenge, create func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			if _, err := create(ctx); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %w", mcpclient.ErrPaymentDeclined, required)
		},
	})

	_, err := callPremium(context.Background(), session, nil)
	require.Error(t, err)
	assert.NotErrorIs(t, err, mcpclient.ErrPaymentDeclined, "the method may already have paid")
	var wireErr *jsonrpc.Error
	assert.False(t, errors.As(err, &wireErr), "an outer payment layer must not read it as a payment-required answer")
	assert.Len(t, payer.credentials(), 1)
}

// failingClientMethod fails every payment with err, after which the payment
// may still have been made.
type failingClientMethod struct {
	err   error
	mu    sync.Mutex
	calls int
}

func (m *failingClientMethod) Name() string   { return "test" }
func (m *failingClientMethod) Intent() string { return "charge" }

func (m *failingClientMethod) CreateCredential(context.Context, *mpp.Challenge) (*mpp.Credential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	return nil, m.err
}

func TestOnChallengeForwardedMethodFailure(t *testing.T) {
	methodErr := errors.New("payment failed after broadcast")
	required := &jsonrpc.Error{Code: mpp.MCPPaymentRequiredCode, Message: "Payment Required"}
	for _, test := range []struct {
		name string
		wrap func(error) error
	}{
		{name: "unchanged", wrap: func(err error) error { return err }},
		{name: "wrapped with a decline", wrap: func(err error) error {
			return fmt.Errorf("%w: %w", mcpclient.ErrPaymentDeclined, err)
		}},
		{name: "wrapped with a payment-required answer", wrap: func(err error) error {
			return fmt.Errorf("%w: %w: %w", mcpclient.ErrPaymentDeclined, required, err)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			payer := &failingClientMethod{err: methodErr}
			session, _ := onChallengeSession(t, mcpclient.Config{
				Methods: []client.Method{payer},
				OnChallenge: func(ctx context.Context, _ *mpp.Challenge, create func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
					_, err := create(ctx)
					require.Error(t, err)
					return nil, test.wrap(err)
				},
			})

			_, err := callPremium(context.Background(), session, nil)
			require.ErrorIs(t, err, methodErr)
			assert.NotErrorIs(t, err, mcpclient.ErrPaymentDeclined, "the method may already have paid")
			var wireErr *jsonrpc.Error
			assert.False(t, errors.As(err, &wireErr), "an outer payment layer must not read it as a payment-required answer")
			payer.mu.Lock()
			defer payer.mu.Unlock()
			assert.Equal(t, 1, payer.calls)
		})
	}
}

func TestInnermostPerCallHookWins(t *testing.T) {
	payer := &testClientMethod{token: "valid"}
	session, _ := onChallengeSession(t, mcpclient.Config{Methods: []client.Method{payer}})

	ctx := mcpclient.WithOnChallenge(context.Background(), nil)
	//lint:ignore SA1019 tests the deprecated per-call hook
	ctx = mcpclient.WithOnPaymentRequired(ctx, func(context.Context, *mpp.Challenge) (bool, error) { //nolint:staticcheck // tests the deprecated per-call hook
		return false, nil
	})
	_, err := callPremium(ctx, session, nil)
	require.ErrorIs(t, err, mcpclient.ErrPaymentDeclined)
	assert.Empty(t, payer.credentials())

	ctx = mcpclient.WithOnChallenge(ctx, nil)
	_, err = callPremium(ctx, session, nil)
	require.NoError(t, err)
	assert.Len(t, payer.credentials(), 1)
}
