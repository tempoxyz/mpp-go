package server

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

const routeBindingSecret = "route-binding-secret-key-of-at-least-32-bytes"

// recordingIntent records every request a method is asked to verify.
type recordingIntent struct {
	calls    atomic.Int32
	requests []map[string]any
}

func (*recordingIntent) Name() string { return "charge" }

func (i *recordingIntent) Verify(_ context.Context, _ *mpp.Credential, request map[string]any) (*mpp.Receipt, error) {
	i.calls.Add(1)
	i.requests = append(i.requests, request)
	return mpp.Success("tempo", "0xabc"), nil
}

func routeRequest1() map[string]any {
	return map[string]any{
		"amount":     "1",
		"currency":   "0x20c0000000000000000000000000000000000001",
		"recipient":  "0x70997970c51812dc3a010c7d01b50e0d17dc79c8",
		"externalId": "order_1",
		"methodDetails": map[string]any{
			"chainId": "4217",
			"memo":    "0x" + strings.Repeat("11", 32),
		},
	}
}

func withRouteField(request map[string]any, key string, value any) map[string]any {
	out := map[string]any{}
	for k, v := range request {
		out[k] = v
	}
	if value == nil {
		delete(out, key)
	} else {
		out[key] = value
	}
	return out
}

func withMethodDetail(request map[string]any, key string, value any) map[string]any {
	details := map[string]any{}
	for k, v := range request["methodDetails"].(map[string]any) {
		details[k] = v
	}
	details[key] = value
	return withRouteField(request, "methodDetails", details)
}

// A Credential issued for one route is rejected, before the method runs, on a
// route whose terms differ in any bound field, and the method never sees the
// Credential's echo.
func TestVerifyOrChallengeRejectsCredentialFromRouteWithOtherTerms(t *testing.T) {
	issuedRequest := routeRequest1()
	body := []byte("{\"q\":1}")
	issued := mpptest.NewChallenge(routeBindingSecret, "api.example.com", "tempo", "charge", issuedRequest,
		mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)),
		mpp.WithDigest(mpp.ComputeBodyDigest(body)),
		mpp.WithMeta(map[string]string{"plan": "pro"}),
	)
	authorization := mpptest.FormatCredential(issued.NewCredential(map[string]any{"type": "hash", "hash": "0xabc123"}))

	route := func(request map[string]any) VerifyParams {
		return VerifyParams{
			Authorization: authorization,
			Intent:        &recordingIntent{},
			Request:       request,
			Body:          body,
			Realm:         "api.example.com",
			SecretKey:     routeBindingSecret,
			Method:        "tempo",
			Meta:          map[string]string{"plan": "pro"},
		}
	}

	cases := map[string]func(*VerifyParams){
		"amount": func(p *VerifyParams) { p.Request = withRouteField(p.Request, "amount", "2") },
		"currency": func(p *VerifyParams) {
			p.Request = withRouteField(p.Request, "currency", "0x20c0000000000000000000000000000000000002")
		},
		"recipient": func(p *VerifyParams) {
			p.Request = withRouteField(p.Request, "recipient", "0x0000000000000000000000000000000000000002")
		},
		"externalId": func(p *VerifyParams) {
			p.Request = withRouteField(p.Request, "externalId", "order_2")
		},
		"missing externalId": func(p *VerifyParams) { p.Request = withRouteField(p.Request, "externalId", nil) },
		"memo": func(p *VerifyParams) {
			p.Request = withMethodDetail(p.Request, "memo", "0x"+strings.Repeat("22", 32))
		},
		"chainId":  func(p *VerifyParams) { p.Request = withMethodDetail(p.Request, "chainId", "42431") },
		"realm":    func(p *VerifyParams) { p.Realm = "other.example.com" },
		"method":   func(p *VerifyParams) { p.Method = "stripe" },
		"body":     func(p *VerifyParams) { p.Body = []byte("{\"q\":2}") },
		"no body":  func(p *VerifyParams) { p.Body = nil },
		"metadata": func(p *VerifyParams) { p.Meta = map[string]string{"plan": "free"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			params := route(routeRequest1())
			mutate(&params)
			intent := params.Intent.(*recordingIntent)
			result, err := VerifyOrChallenge(context.Background(), params)
			require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
			require.NotNil(t, result)
			assert.NotNil(t, result.Challenge, "a rejected Credential gets a fresh Challenge")
			assert.Nil(t, result.Receipt)
			assert.Zero(t, intent.calls.Load(), "the method runs only for a bound Credential")
		})
	}

	t.Run("same route", func(t *testing.T) {
		params := route(routeRequest1())
		intent := params.Intent.(*recordingIntent)
		result, err := VerifyOrChallenge(context.Background(), params)
		require.NoError(t, err)
		require.NotNil(t, result.Receipt)
		assert.EqualValues(t, 1, intent.calls.Load())
	})
}

// The method gets the route's request, not the Credential's echo of it: where
// binding compares addresses without case, the route's spelling reaches the
// method.
func TestVerifyOrChallengePassesRouteRequestToMethod(t *testing.T) {
	issuedRequest := map[string]any{"amount": "1", "currency": checksummedAddress, "recipient": checksummedAddress}
	issued := mpptest.NewChallenge(routeBindingSecret, "api.example.com", "tempo", "charge", issuedRequest,
		mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)))
	authorization := mpptest.FormatCredential(issued.NewCredential(map[string]any{"type": "hash", "hash": "0xabc123"}))

	routeRequest := map[string]any{
		"amount":    "1",
		"currency":  strings.ToLower(checksummedAddress),
		"recipient": strings.ToLower(checksummedAddress),
	}
	intent := &recordingIntent{}
	result, err := VerifyOrChallenge(context.Background(), VerifyParams{
		Authorization: authorization,
		Intent:        intent,
		Request:       routeRequest,
		Realm:         "api.example.com",
		SecretKey:     routeBindingSecret,
		Method:        "tempo",
	})
	require.NoError(t, err)
	require.NotNil(t, result.Receipt)
	require.Len(t, intent.requests, 1)
	assert.Equal(t, routeRequest, intent.requests[0])
	assert.NotEqual(t, issuedRequest, intent.requests[0])
}

func TestBindCredentialWithoutRouteReturnsEchoedRequest(t *testing.T) {
	request := routeRequest1()
	issued := mpptest.NewChallenge(routeBindingSecret, "api.example.com", "tempo", "charge", request,
		mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)))
	credential := issued.NewCredential(map[string]any{"type": "hash", "hash": "0xabc123"})
	terms := routeTerms{
		SecretKey:     routeBindingSecret,
		Realm:         "api.example.com",
		Method:        "tempo",
		AcceptsIntent: func(name string) bool { return name == "charge" },
	}

	bound, err := bindCredential(credential, terms)
	require.NoError(t, err)
	assert.True(t, mpp.ChallengeBoundJSONEqual(request, bound.Request))
	assert.Equal(t, issued.ID, bound.Challenge.ID)

	terms.Realm = "other.example.com"
	_, err = bindCredential(credential, terms)
	require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)

	terms.Realm = "api.example.com"
	terms.SecretKey = "another-secret-key-of-at-least-32-bytes-long"
	_, err = bindCredential(credential, terms)
	require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)

	_, err = bindCredential(nil, terms)
	require.ErrorIs(t, err, mpp.ErrorTypeMalformedCredential)
}
