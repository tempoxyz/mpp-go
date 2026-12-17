package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// rebuildTestMethod is a charge method whose request hook (BuildChargeRequest)
// and intent are supplied by each test.
type rebuildTestMethod struct {
	rebuild bool
	build   func(ChargeParams) (map[string]any, error)
	verify  func(*mpp.Credential) error
}

func (m rebuildTestMethod) Name() string { return "deposit" }

func (m rebuildTestMethod) Intents() map[string]Intent {
	return map[string]Intent{"charge": rebuildTestIntent{verify: m.verify}}
}

func (m rebuildTestMethod) BuildChargeRequest(params ChargeParams) (map[string]any, error) {
	return m.build(params)
}

func (m rebuildTestMethod) RebuildChallengeOnFailure() bool { return m.rebuild }

type rebuildTestIntent struct {
	verify func(*mpp.Credential) error
}

func (rebuildTestIntent) Name() string { return "charge" }

func (i rebuildTestIntent) Verify(_ context.Context, credential *mpp.Credential, _ map[string]any) (*mpp.Receipt, error) {
	if err := i.verify(credential); err != nil {
		return nil, err
	}
	return mpp.Success("deposit", "0xreceipt"), nil
}

// echoedRecipient returns the recipient the Credential in params paid, if any.
func echoedRecipient(params ChargeParams) string {
	header, err := mpp.FindPaymentAuthorizationStrict(params.Authorization)
	if err != nil || header == "" {
		return ""
	}
	credential, err := mpp.ParseCredential(header)
	if err != nil {
		return ""
	}
	request, err := echoedRequestMap(credential)
	if err != nil {
		return ""
	}
	recipient, _ := request["recipient"].(string)
	return recipient
}

func rebuildTestServer(t *testing.T, method rebuildTestMethod) *Mpp {
	t.Helper()
	m, err := New(method, composeRealm, composeSecret)
	require.NoError(t, err)
	return m
}

func payChallenge(t *testing.T, challenge *mpp.Challenge) string {
	t.Helper()
	return mustFormatCredential(t, challenge.NewCredential(map[string]any{"hash": "0xtx"}))
}

func TestRetryChallengeAfterFailedVerifyBuildsRequestAgain(t *testing.T) {
	var mu sync.Mutex
	next, current := 1, "addr-1"
	spent := map[string]bool{}
	m := rebuildTestServer(t, rebuildTestMethod{
		rebuild: true,
		build: func(params ChargeParams) (map[string]any, error) {
			mu.Lock()
			defer mu.Unlock()
			recipient := current
			if paid := echoedRecipient(params); paid != "" && !spent[paid] {
				recipient = paid
			}
			return map[string]any{"amount": params.Amount, "currency": "usd", "recipient": recipient}, nil
		},
		verify: func(credential *mpp.Credential) error {
			// The payment was refunded, and its single-use recipient is retired.
			request, err := echoedRequestMap(credential)
			if err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			spent[request["recipient"].(string)] = true
			next++
			current = fmt.Sprintf("addr-%d", next)
			return mpp.ErrVerificationFailed("payment was refunded")
		},
	})
	ctx := context.Background()

	result, err := m.Charge(ctx, ChargeParams{Amount: "1"})
	require.NoError(t, err)
	payments := []any{result.Challenge.Request["recipient"]}
	for range 2 {
		result, err = m.Charge(ctx, ChargeParams{Amount: "1", Authorization: payChallenge(t, result.Challenge)})
		require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
		require.NotNil(t, result)
		require.Len(t, result.Challenges, 1)
		assert.Same(t, result.Challenge, result.Challenges[0])
		payments = append(payments, result.Challenge.Request["recipient"])
	}
	// Each retry offers the recipient set after the last verify, never a retired one.
	assert.Equal(t, []any{"addr-1", "addr-2", "addr-3"}, payments)
}

func TestRetryChallengeRebuildHasNoCredentialAndKeepsBodyDigest(t *testing.T) {
	var credentials []bool
	m := rebuildTestServer(t, rebuildTestMethod{
		rebuild: true,
		build: func(params ChargeParams) (map[string]any, error) {
			credentials = append(credentials, params.Authorization != "" || params.PaymentAuthorization != "")
			return map[string]any{"amount": params.Amount, "currency": "usd"}, nil
		},
		verify: func(*mpp.Credential) error { return mpp.ErrVerificationFailed("rejected") },
	})
	ctx := context.Background()
	body := []byte(`{"prompt":"hello"}`)

	first, err := m.Charge(ctx, ChargeParams{Amount: "1", Body: body})
	require.NoError(t, err)
	credentials = nil

	retry, err := m.Charge(ctx, ChargeParams{Amount: "1", Body: body, Authorization: payChallenge(t, first.Challenge)})
	require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	// The first call carries the Credential; the rebuild runs as a fresh 402 would.
	assert.Equal(t, []bool{true, false}, credentials)
	assert.Equal(t, mpp.ComputeBodyDigest(body), retry.Challenge.Digest)
	assert.NotEqual(t, first.Challenge.ID, retry.Challenge.ID)
}

func TestRetryChallengeReusesOriginalWithoutOptIn(t *testing.T) {
	calls := 0
	m := rebuildTestServer(t, rebuildTestMethod{
		build: func(params ChargeParams) (map[string]any, error) {
			calls++
			return map[string]any{"amount": params.Amount, "currency": "usd"}, nil
		},
		verify: func(*mpp.Credential) error { return mpp.ErrVerificationFailed("rejected") },
	})
	ctx := context.Background()

	first, err := m.Charge(ctx, ChargeParams{Amount: "1"})
	require.NoError(t, err)
	calls = 0

	retry, err := m.Charge(ctx, ChargeParams{Amount: "1", Authorization: payChallenge(t, first.Challenge)})
	require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	// Only the Credential's own request build runs; the retry is not rebuilt.
	assert.Equal(t, 1, calls)
	assert.Equal(t, first.Challenge.ID, retry.Challenge.ID)
}

func TestRetryChallengeRebuildFallsBackToOriginal(t *testing.T) {
	ctx := context.Background()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	for _, tc := range []struct {
		name  string
		build func() (map[string]any, error)
	}{
		{"error", func() (map[string]any, error) { return nil, errors.New("quote service down") }},
		{"panic", func() (map[string]any, error) { panic("quote service down") }},
		{"timeout", func() (map[string]any, error) {
			<-release
			return map[string]any{"amount": "1", "currency": "eur"}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore := retryChallengeTimeout
			retryChallengeTimeout = 50 * time.Millisecond
			t.Cleanup(func() { retryChallengeTimeout = restore })
			var rebuilding atomic.Bool
			m := rebuildTestServer(t, rebuildTestMethod{
				rebuild: true,
				build: func(params ChargeParams) (map[string]any, error) {
					if rebuilding.Load() && params.Authorization == "" {
						return tc.build()
					}
					return map[string]any{"amount": params.Amount, "currency": "usd"}, nil
				},
				verify: func(*mpp.Credential) error { return mpp.ErrVerificationFailed("rejected") },
			})

			first, err := m.Charge(ctx, ChargeParams{Amount: "1"})
			require.NoError(t, err)
			rebuilding.Store(true)

			start := time.Now()
			retry, err := m.Charge(ctx, ChargeParams{Amount: "1", Authorization: payChallenge(t, first.Challenge)})
			require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
			// The 402 goes out with the original Challenge once the bound passes.
			assert.Less(t, time.Since(start), time.Second)
			assert.Equal(t, first.Challenge.ID, retry.Challenge.ID)
			assert.Equal(t, first.Challenge.Request, retry.Challenge.Request)
		})
	}
}

func TestRetryChallengeRebuildKeepsApplicationAuthorization(t *testing.T) {
	var rebuilt []string
	method := rebuildTestMethod{
		rebuild: true,
		build: func(params ChargeParams) (map[string]any, error) {
			if params.PaymentAuthorization == "" {
				rebuilt = append(rebuilt, params.Authorization)
			}
			return map[string]any{"amount": params.Amount, "currency": "usd"}, nil
		},
		verify: func(*mpp.Credential) error { return mpp.ErrVerificationFailed("rejected") },
	}
	m, err := New(method, composeRealm, composeSecret, WithRequiresAuth(true))
	require.NoError(t, err)
	ctx := context.Background()

	first, err := m.Charge(ctx, ChargeParams{Amount: "1", Authorization: "Bearer api-key"})
	require.NoError(t, err)
	rebuilt = nil

	_, err = m.Charge(ctx, ChargeParams{
		Amount:               "1",
		Authorization:        "Bearer api-key",
		PaymentAuthorization: payChallenge(t, first.Challenge),
	})
	require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	// The rebuild sees the application credential, as a fresh 402 does.
	assert.Equal(t, []string{"Bearer api-key"}, rebuilt)
}

func TestRetryChallengeSkipsRebuildForPaymentOutcomeUnknown(t *testing.T) {
	calls := 0
	m := rebuildTestServer(t, rebuildTestMethod{
		rebuild: true,
		build: func(params ChargeParams) (map[string]any, error) {
			calls++
			return map[string]any{"amount": params.Amount, "currency": "usd"}, nil
		},
		verify: func(credential *mpp.Credential) error {
			return mpp.ErrPaymentOutcomeUnknown(credential.Challenge.ID)
		},
	})
	ctx := context.Background()

	first, err := m.Charge(ctx, ChargeParams{Amount: "1"})
	require.NoError(t, err)
	calls = 0

	_, err = m.Charge(ctx, ChargeParams{Amount: "1", Authorization: payChallenge(t, first.Challenge)})
	require.ErrorIs(t, err, mpp.ErrorTypePaymentOutcomeUnknown)
	// That 402 carries no Challenge, so nothing is rebuilt.
	assert.Equal(t, 1, calls)
}

// rebuildOffersMethod offers one request per currency in currencies().
type rebuildOffersMethod struct {
	currencies func(ChargeParams) []string
}

func (rebuildOffersMethod) Name() string { return "deposit" }

func (rebuildOffersMethod) Intents() map[string]Intent {
	return map[string]Intent{"charge": rebuildTestIntent{verify: func(*mpp.Credential) error {
		return mpp.ErrVerificationFailed("rejected")
	}}}
}

func (m rebuildOffersMethod) BuildChargeRequests(params ChargeParams) ([]map[string]any, error) {
	var requests []map[string]any
	for _, currency := range m.currencies(params) {
		requests = append(requests, map[string]any{"amount": params.Amount, "currency": currency})
	}
	return requests, nil
}

func (rebuildOffersMethod) RebuildChallengeOnFailure() bool { return true }

func TestRetryChallengeRebuildKeepsThePaidOffer(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		rebuilt []string
		want    string
		rebuild bool
	}{
		{"reordered", []string{"eur", "usd"}, "eur", true},
		{"offer dropped", []string{"usd"}, "eur", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := New(rebuildOffersMethod{currencies: func(params ChargeParams) []string {
				if params.Authorization == "" && params.Description == "rebuild" {
					return tc.rebuilt
				}
				return []string{"usd", "eur"}
			}}, composeRealm, composeSecret)
			require.NoError(t, err)

			first, err := m.Charge(ctx, ChargeParams{Amount: "1"})
			require.NoError(t, err)
			require.Len(t, first.Challenges, 2)
			paid := first.Challenges[1]
			require.Equal(t, "eur", paid.Request["currency"])

			retry, err := m.Charge(ctx, ChargeParams{Amount: "1", Description: "rebuild", Authorization: payChallenge(t, paid)})
			require.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
			// The retry Challenge is always the offer the Credential paid.
			assert.Equal(t, tc.want, retry.Challenge.Request["currency"])
			if !tc.rebuild {
				assert.Equal(t, paid.ID, retry.Challenge.ID)
			}
		})
	}
}
