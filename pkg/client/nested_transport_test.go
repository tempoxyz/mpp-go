package client

import (
	"context"
	"math/big"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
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

// The response a Transport returns names the request it sent, without the
// mark it puts on the request it hands its inner RoundTripper: a caller that
// sends that request again, or derives a request from its context, through a
// payment client is not refused as nested.
func TestTransport_ResponseRequestIsNotMarked(t *testing.T) {
	server := paidChallengeServer(spendingChallenge(t))
	inner := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := server(req)
		if resp != nil {
			resp.Request = req
		}
		return resp, err
	})
	hc, err := NewHTTPClient([]Method{&countingMethod{}}, WithHTTPClient(&http.Client{Transport: inner}))
	require.NoError(t, err)
	resp, err := hc.Get("https://example.test/paid")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.NotNil(t, resp.Request)
	assert.Nil(t, resp.Request.Context().Value(enclosingTransportContextKey{}))

	again, err := hc.Do(resp.Request)
	require.NoError(t, err)
	_ = again.Body.Close()
	follow, err := http.NewRequestWithContext(resp.Request.Context(), http.MethodGet, "https://example.test/next", nil)
	require.NoError(t, err)
	next, err := hc.Do(follow)
	require.NoError(t, err)
	_ = next.Body.Close()
	assert.Equal(t, http.StatusOK, next.StatusCode)
}

// A caller's own Credential that a nested payment Transport refuses is still
// reported for reconciliation: a wrapper may have sent it elsewhere before
// handing the request to the nested Transport.
func TestTransport_NestedRefusalOfCallerCredentialKeepsReconciliation(t *testing.T) {
	challenge := mpptest.NewChallenge("spending-test-secret-key-at-least-32-bytes", "example.test", "tempo", "charge",
		map[string]any{"amount": "1000", "currency": "USD", "recipient": "merchant"})
	credential := challenge.NewCredential(map[string]any{"type": "hash", "hash": "0x01"})
	authorization, err := mpp.FormatCredential(credential)
	require.NoError(t, err)
	inner, err := NewHTTPTransport([]Method{&countingMethod{}}, paidChallengeServer(spendingChallenge(t)))
	require.NoError(t, err)
	wrapper := roundTripFunc(func(req *http.Request) (*http.Response, error) { return inner.RoundTrip(req) })
	outer, err := NewHTTPTransport([]Method{&countingMethod{}}, wrapper)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	req.Header.Set(mpp.HeaderAuthorization, authorization)
	_, err = outer.RoundTrip(req)
	require.ErrorIs(t, err, errNestedTransport)
	var unknown *PaymentOutcomeUnknownError
	require.ErrorAs(t, err, &unknown)
	assert.Equal(t, "0x01", unknown.TransactionHash)
}

// Every payment Transport below another one's inner RoundTripper is refused
// before anything is sent or paid, whatever the request it is given: a
// forwarded copy with its method, origin, path or headers rewritten, or a new
// request built from the forwarded context.
func TestTransport_RefusesPaymentBelowInnerRoundTripper(t *testing.T) {
	cases := map[string]func(*http.Request) (*http.Request, error){
		"rewritten path": func(req *http.Request) (*http.Request, error) {
			sub := req.Clone(req.Context())
			sub.URL.Path = "/v1" + sub.URL.Path
			return sub, nil
		},
		"rewritten origin": func(req *http.Request) (*http.Request, error) {
			sub := req.Clone(req.Context())
			sub.URL.Host = "upstream.test"
			sub.Host = ""
			return sub, nil
		},
		"rewritten method without Accept-Payment": func(req *http.Request) (*http.Request, error) {
			sub := req.Clone(req.Context())
			sub.Method = http.MethodPost
			sub.Header.Del(mpp.HeaderAcceptPayment)
			return sub, nil
		},
		"new request to another target": func(req *http.Request) (*http.Request, error) {
			return http.NewRequestWithContext(req.Context(), http.MethodGet, "https://upstream.test/data", nil)
		},
		"new request with its own Accept-Payment": func(req *http.Request) (*http.Request, error) {
			sub, err := http.NewRequestWithContext(req.Context(), http.MethodPost, req.URL.String(), strings.NewReader("{}"))
			if err == nil {
				sub.Header.Set(mpp.HeaderAcceptPayment, "tempo/*;q=0.9")
			}
			return sub, err
		},
	}
	for name, forward := range cases {
		t.Run(name, func(t *testing.T) {
			var served atomic.Int32
			server := paidChallengeServer(spendingChallenge(t))
			counted := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				served.Add(1)
				return server(req)
			})
			innerMethod := &countingMethod{}
			inner, err := NewHTTPTransport([]Method{innerMethod}, counted)
			require.NoError(t, err)
			outerMethod := &countingMethod{}
			outer, err := NewHTTPTransport([]Method{outerMethod}, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				sub, err := forward(req)
				if err != nil {
					return nil, err
				}
				return inner.RoundTrip(sub)
			}))
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
			require.NoError(t, err)
			resp, err := outer.RoundTrip(req)
			require.ErrorIs(t, err, errNestedTransport)
			assert.Nil(t, resp)
			assert.Zero(t, innerMethod.calls.Load())
			assert.Zero(t, outerMethod.calls.Load())
			assert.Zero(t, served.Load(), "the server was called")
		})
	}
}

// Code below the inner RoundTripper that pays a separate request, such as a
// handler called in process that pays an upstream API, sends it with a
// context that is not derived from the forwarded one.
func TestTransport_SeparateRequestWithOwnContextIsPaid(t *testing.T) {
	server := paidChallengeServer(spendingChallenge(t))
	upstreamMethod := &countingMethod{}
	upstream, err := NewHTTPClient([]Method{upstreamMethod}, WithHTTPClient(&http.Client{Transport: server}))
	require.NoError(t, err)
	wrapper := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		sub, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://upstream.test/data", nil)
		if err != nil {
			return nil, err
		}
		resp, err := upstream.Do(sub)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
		return server(req)
	})
	outer, err := NewHTTPTransport([]Method{&countingMethod{}}, wrapper)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	resp, err := outer.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Positive(t, upstreamMethod.calls.Load(), "the separate request was not paid")
}

// SelectChallengeCandidates sends nothing, so an http.DefaultTransport that
// is itself a payment Transport does not make it fail.
func TestSelectChallengeCandidatesWithPaymentDefaultTransport(t *testing.T) {
	payment, err := NewHTTPTransport([]Method{&countingMethod{}}, http.DefaultTransport)
	require.NoError(t, err)
	saved := http.DefaultTransport
	http.DefaultTransport = payment
	t.Cleanup(func() { http.DefaultTransport = saved })
	challenge := mpptest.NewChallenge("spending-test-secret-key-at-least-32-bytes", "example.test", "tempo", "charge",
		map[string]any{"amount": "1000", "currency": "USD", "recipient": "merchant"})
	candidates, err := SelectChallengeCandidates([]mpp.Challenge{*challenge}, []Method{&countingMethod{}}, nil)
	require.NoError(t, err)
	assert.Len(t, candidates, 1)
}

// A Response.Request the inner RoundTripper sets to a request other than the
// one the Transport handed it, such as the last request of redirects it
// followed, is kept.
func TestTransport_InnerResponseRequestIsKept(t *testing.T) {
	final, err := http.NewRequest(http.MethodGet, "https://example.test/moved", nil)
	require.NoError(t, err)
	inner := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: final}, nil
	})
	transport, err := NewHTTPTransport([]Method{&countingMethod{}}, inner)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Same(t, final, resp.Request)
}

// A Response.Request the inner RoundTripper set to a copy of the request it
// was handed keeps the copy's fields but not the mark: a caller that sends it
// again, or derives a same-target request from its context, is not refused.
func TestTransport_CopiedResponseRequestIsNotMarked(t *testing.T) {
	server := paidChallengeServer(spendingChallenge(t))
	inner := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := server(req)
		if resp != nil {
			copied := req.Clone(req.Context())
			copied.Header.Set("X-Copied", "1")
			resp.Request = copied
		}
		return resp, err
	})
	hc, err := NewHTTPClient([]Method{&countingMethod{}}, WithHTTPClient(&http.Client{Transport: inner}))
	require.NoError(t, err)
	resp, err := hc.Get("https://example.test/paid")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.NotNil(t, resp.Request)
	assert.Equal(t, "1", resp.Request.Header.Get("X-Copied"))
	assert.Nil(t, resp.Request.Context().Value(enclosingTransportContextKey{}))

	again, err := hc.Do(resp.Request)
	require.NoError(t, err)
	_ = again.Body.Close()
	follow, err := http.NewRequestWithContext(resp.Request.Context(), http.MethodGet, "https://example.test/paid", nil)
	require.NoError(t, err)
	next, err := hc.Do(follow)
	require.NoError(t, err)
	_ = next.Body.Close()
	assert.Equal(t, http.StatusOK, next.StatusCode)
}

// unwrapRoundTripper is a RoundTripper wrapper that exposes what it wraps.
type unwrapRoundTripper struct{ next http.RoundTripper }

func (u unwrapRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return u.next.RoundTrip(req)
}
func (u unwrapRoundTripper) Unwrap() http.RoundTripper { return u.next }

// A payment Transport behind RoundTrippers that implement Unwrap is refused
// when the outer one is built, by every constructor, before anything is sent.
func TestNewRefusesNestedPaymentTransportAtConstruction(t *testing.T) {
	var served atomic.Int32
	server := paidChallengeServer(spendingChallenge(t))
	counted := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		served.Add(1)
		return server(req)
	})
	innerMethod := &countingMethod{}
	inner, err := NewHTTPTransport([]Method{innerMethod}, counted)
	require.NoError(t, err)
	innerClient, err := NewHTTPClient([]Method{innerMethod}, WithHTTPClient(&http.Client{Transport: counted}))
	require.NoError(t, err)

	for _, test := range []struct {
		name  string
		inner http.RoundTripper
	}{
		{"direct", inner},
		{"one wrapper", unwrapRoundTripper{inner}},
		{"two wrappers", unwrapRoundTripper{unwrapRoundTripper{inner}}},
		{"payment http.Client transport", innerClient.Transport},
	} {
		t.Run(test.name, func(t *testing.T) {
			outer := &countingMethod{}
			transport, err := NewHTTPTransport([]Method{outer}, test.inner)
			require.ErrorIs(t, err, errNestedTransport)
			assert.Nil(t, transport)

			hc, err := NewHTTPClient([]Method{outer}, WithHTTPClient(&http.Client{Transport: test.inner}))
			require.ErrorIs(t, err, errNestedTransport)
			assert.Nil(t, hc)

			c := New([]Method{outer}, WithHTTPClient(&http.Client{Transport: test.inner}))
			require.ErrorIs(t, c.Err(), errNestedTransport)
			req, err := http.NewRequest(http.MethodPost, "https://example.test/paid", strings.NewReader("body"))
			require.NoError(t, err)
			resp, err := c.Do(req)
			assert.Nil(t, resp)
			require.ErrorIs(t, err, errNestedTransport)
			_, err = c.Get(context.Background(), "https://example.test/paid")
			require.ErrorIs(t, err, errNestedTransport)

			assert.Zero(t, outer.calls.Load())
			assert.Zero(t, served.Load(), "a request was sent")
		})
	}
}

// A payment Transport wrapped by a RoundTripper that does not implement
// Unwrap cannot be found when the outer one is built; it is refused when a
// request reaches it.
func TestNewAcceptsOpaqueWrapperAndRefusesAtRequest(t *testing.T) {
	inner, err := NewHTTPTransport([]Method{&countingMethod{}}, paidChallengeServer(spendingChallenge(t)))
	require.NoError(t, err)
	opaque := roundTripFunc(func(req *http.Request) (*http.Response, error) { return inner.RoundTrip(req) })
	c := New([]Method{&countingMethod{}}, WithHTTPClient(&http.Client{Transport: opaque}))
	require.NoError(t, c.Err())
	resp, err := c.Get(context.Background(), "https://example.test/paid")
	assert.Nil(t, resp)
	require.ErrorIs(t, err, errNestedTransport)
}

// A payment-free chain of unwrapping RoundTrippers is accepted, and one that
// unwraps to itself does not hang construction.
func TestNewWalksUnwrapChainsSafely(t *testing.T) {
	server := paidChallengeServer(spendingChallenge(t))
	_, err := NewHTTPTransport([]Method{&countingMethod{}}, unwrapRoundTripper{unwrapRoundTripper{server}})
	require.NoError(t, err)

	loop := &selfUnwrapper{}
	_, err = NewHTTPTransport([]Method{&countingMethod{}}, loop)
	require.NoError(t, err)

	var nilWrapped unwrapRoundTripper
	_, err = NewHTTPTransport([]Method{&countingMethod{}}, nilWrapped)
	require.NoError(t, err)
}

type selfUnwrapper struct{}

func (s *selfUnwrapper) RoundTrip(*http.Request) (*http.Response, error) { return nil, nil }
func (s *selfUnwrapper) Unwrap() http.RoundTripper                       { return s }

// Client, NewHTTPClient and NewHTTPTransport share one engine: the same
// methods and options pay the same 402 once, whichever entry point sends it.
func TestEntryPointsPayOnceThroughOneTransport(t *testing.T) {
	for _, test := range []struct {
		name string
		send func(t *testing.T, method Method, server http.RoundTripper) (*http.Response, error)
	}{
		{"Client.Get", func(t *testing.T, method Method, server http.RoundTripper) (*http.Response, error) {
			c := New([]Method{method}, WithHTTPClient(&http.Client{Transport: server}))
			require.NoError(t, c.Err())
			return c.Get(context.Background(), "https://example.test/paid")
		}},
		{"NewHTTPClient", func(t *testing.T, method Method, server http.RoundTripper) (*http.Response, error) {
			hc, err := NewHTTPClient([]Method{method}, WithHTTPClient(&http.Client{Transport: server}))
			require.NoError(t, err)
			return hc.Get("https://example.test/paid")
		}},
		{"NewHTTPTransport", func(t *testing.T, method Method, server http.RoundTripper) (*http.Response, error) {
			transport, err := NewHTTPTransport([]Method{method}, server)
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodGet, "https://example.test/paid", nil)
			require.NoError(t, err)
			return transport.RoundTrip(req)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			method := &countingMethod{}
			resp, err := test.send(t, method, paidChallengeServer(spendingChallenge(t)))
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, int32(1), method.calls.Load())
		})
	}
}
