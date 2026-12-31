package chargeserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/client"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
	stripeclient "github.com/tempoxyz/mpp-go/pkg/stripe/client"
	stripecharge "github.com/tempoxyz/mpp-go/pkg/stripe/server"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// decliningStripe declines every PaymentIntent, and replays its stored decline
// with Idempotent-Replayed for an idempotency key it has seen, as Stripe does.
type decliningStripe struct {
	mu       sync.Mutex
	keys     []string
	replayed int
	server   *httptest.Server
}

func newDecliningStripe(t *testing.T) *decliningStripe {
	t.Helper()
	fake := &decliningStripe{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		fake.mu.Lock()
		for _, seen := range fake.keys {
			if seen == key {
				fake.replayed++
				w.Header().Set("Idempotent-Replayed", "true")
				break
			}
		}
		fake.keys = append(fake.keys, key)
		fake.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, `{"error":{"type":"card_error","code":"card_declined"}}`)
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

// payThroughClient pays a Stripe charge route through the HTTP client with
// payer and returns the final response's status and problem.
func payThroughClient(t *testing.T, fake *decliningStripe, payer *stripeclient.Method) (int, map[string]any) {
	t.Helper()
	method, err := stripecharge.New(stripecharge.Config{
		Store:     tempo.NewMemoryStore(),
		APIBase:   fake.server.URL,
		Currency:  "usd",
		Decimals:  2,
		NetworkID: "profile_123",
		SecretKey: stripeKey,
	})
	require.NoError(t, err)
	payments := newServer(t, method, realm, hmacSecret)
	resource := httptest.NewServer(server.ChargeMiddleware(payments, server.ChargeParams{Amount: "1.00"})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "paid")
	})))
	t.Cleanup(resource.Close)

	resp, err := client.New([]client.Method{payer}).Get(context.Background(), resource.URL)
	require.NoError(t, err)
	defer resp.Body.Close()
	var problem map[string]any
	if resp.StatusCode == http.StatusPaymentRequired {
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&problem))
	}
	return resp.StatusCode, problem
}

// A declined card paid through the HTTP client ends as the decline: each round
// gets a new Credential with a new SPT, as in mppx's client, so Stripe charges
// it afresh instead of replaying the first decline.
func TestClientPaymentEndsAsDecline(t *testing.T) {
	t.Parallel()
	fake := newDecliningStripe(t)
	var tokens int
	payer, err := stripeclient.New(stripeclient.Config{CreateToken: func(context.Context, stripeclient.Terms) (string, error) {
		tokens++
		return fmt.Sprintf("spt_%d", tokens), nil
	}})
	require.NoError(t, err)

	status, problem := payThroughClient(t, fake, payer)
	assert.Equal(t, http.StatusPaymentRequired, status)
	assert.Equal(t, string(mpp.ErrorTypeVerificationFailed), problem["type"])
	assert.Equal(t, string(stripecharge.CodeCardDeclined), problem["code"])
	assert.Equal(t, 3, tokens, "a new SPT for each Credential, up to the retry limit")
	assert.Len(t, fake.keys, 3)
	assert.Zero(t, fake.replayed, "no Credential is sent again")
}

// A client that holds one SPT (Config.SPT, as mppx's string spt) pays every
// round with it: Stripe replays the first decline for the second Credential,
// which is answered as already processed, as in mppx.
func TestClientPaymentWithOneSPTEndsAsReplayed(t *testing.T) {
	t.Parallel()
	fake := newDecliningStripe(t)
	payer, err := stripeclient.New(stripeclient.Config{SPT: "spt_123"})
	require.NoError(t, err)

	status, problem := payThroughClient(t, fake, payer)
	assert.Equal(t, http.StatusPaymentRequired, status)
	assert.Equal(t, string(mpp.ErrorTypeInvalidChallenge), problem["type"])
	assert.Equal(t, "credential_replayed", problem["code"])
	assert.Len(t, fake.keys, 2)
	assert.Equal(t, 1, fake.replayed)
}
