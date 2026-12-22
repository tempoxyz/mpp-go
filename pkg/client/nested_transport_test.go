package client

import (
	"context"
	"math/big"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// countingMethod pays tempo/charge Challenges and counts the Credentials it
// creates.
type countingMethod struct{ calls atomic.Int32 }

func (*countingMethod) Name() string   { return "tempo" }
func (*countingMethod) Intent() string { return "charge" }
func (m *countingMethod) CreateCredential(_ context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	m.calls.Add(1)
	return challenge.NewCredential(map[string]any{}), nil
}

// A payment Transport refuses to send through another one, directly or
// through a RoundTripper that wraps it: the inner Transport would pay with
// its own options before the outer one could apply its spending limits or
// approval hooks. Nothing is paid and the server is never called.
func TestTransport_RefusesNestedPaymentTransport(t *testing.T) {
	limit := WithMaxPayment(AssetLimit{Network: "tempo", Asset: "USD", Amount: big.NewInt(1)})
	for _, test := range []struct {
		name string
		send func(t *testing.T, outer *countingMethod, inner http.RoundTripper) (*http.Response, error)
	}{
		{"direct", func(t *testing.T, outer *countingMethod, inner http.RoundTripper) (*http.Response, error) {
			_, err := NewHTTPTransport([]Method{outer}, inner, limit)
			require.ErrorIs(t, err, errNestedTransport, "refused when built")
			req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
			require.NoError(t, err)
			return newTestTransport([]Method{outer}, inner, limit).RoundTrip(req)
		}},
		{"wrapped", func(t *testing.T, outer *countingMethod, inner http.RoundTripper) (*http.Response, error) {
			wrapper := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				req = req.Clone(req.Context())
				req.Header.Set("X-Wrapped", "1")
				return inner.RoundTrip(req)
			})
			transport, err := NewHTTPTransport([]Method{outer}, wrapper, limit)
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
			require.NoError(t, err)
			return transport.RoundTrip(req)
		}},
		{"client with a payment http.Client", func(t *testing.T, outer *countingMethod, inner http.RoundTripper) (*http.Response, error) {
			req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
			require.NoError(t, err)
			return New([]Method{outer}, limit, WithHTTPClient(&http.Client{Transport: inner})).Do(req)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var served atomic.Int32
			server := paidChallengeServer(spendingChallenge(t))
			counted := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				served.Add(1)
				return server(req)
			})
			innerMethod, outerMethod := &countingMethod{}, &countingMethod{}
			inner, err := NewHTTPTransport([]Method{innerMethod}, counted)
			require.NoError(t, err)

			resp, err := test.send(t, outerMethod, inner)
			if resp != nil {
				_ = resp.Body.Close()
			}
			require.ErrorIs(t, err, errNestedTransport)
			assert.Nil(t, resp)
			assert.Zero(t, innerMethod.calls.Load(), "the inner Transport paid")
			assert.Zero(t, outerMethod.calls.Load())
			assert.Zero(t, served.Load())
		})
	}
}

// A request an approval hook sends through another payment Transport, with
// the hook's context, is its own request, not one nested in the Transport
// that runs the hook, and is paid.
func TestTransport_HookRequestIsNotNested(t *testing.T) {
	server := paidChallengeServer(spendingChallenge(t))
	nestedMethod := &countingMethod{}
	nested, err := NewHTTPTransport([]Method{nestedMethod}, server)
	require.NoError(t, err)
	transport, err := NewHTTPTransport([]Method{&countingMethod{}}, server,
		WithOnChallenge(func(ctx context.Context, _ *mpp.Challenge, _ func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/nested", nil)
			if err != nil {
				return nil, err
			}
			resp, err := nested.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			return nil, resp.Body.Close()
		}))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(1), nestedMethod.calls.Load())
}
