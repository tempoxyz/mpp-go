package mcp_test

import (
	"context"
	"errors"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/client"
	mcpclient "github.com/tempoxyz/mpp-go/pkg/mcp/client"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// trackingMethod records CreateCredential calls and pays with a fixed token.
type trackingMethod struct {
	token string
	calls atomic.Int32
}

func (m *trackingMethod) Name() string   { return "test" }
func (m *trackingMethod) Intent() string { return "charge" }
func (m *trackingMethod) CreateCredential(_ context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	m.calls.Add(1)
	return challenge.NewCredential(map[string]any{"token": m.token}), nil
}

// TestStackedMiddleware_InnerDeclineBlocksOuterPayment installs two
// Middleware layers on one mcp.Client. The inner layer's OnChallenge
// declines every payment. The outer layer must not pay: neither its
// OnChallenge hook nor its method's CreateCredential may be called, and the
// returned error must match ErrPaymentDeclined.
func TestStackedMiddleware_InnerDeclineBlocksOuterPayment(t *testing.T) {
	// Server that charges 1 in currency A.
	serverMethod := &testMethod{}
	payment := newPayment(t, serverMethod)
	srv := newServer(chargeHandler(payment))

	// Two separate methods, each tracking calls.
	innerMethod := &trackingMethod{token: "inner"}
	outerMethod := &trackingMethod{token: "outer"}

	var outerHookCalled atomic.Int32

	c := mcp.NewClient(&mcp.Implementation{Name: "stacked", Version: "1.0.0"}, nil)

	// Inner layer: declines every challenge.
	c.AddSendingMiddleware(mcpclient.Middleware(mcpclient.Config{
		Methods: []client.Method{innerMethod},
		OnChallenge: func(_ context.Context, _ *mpp.Challenge, _ func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			return nil, mcpclient.ErrPaymentDeclined
		},
	}))

	// Outer layer: would pay, but must never be reached.
	c.AddSendingMiddleware(mcpclient.Middleware(mcpclient.Config{
		Methods: []client.Method{outerMethod},
		OnChallenge: func(_ context.Context, _ *mpp.Challenge, create func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			outerHookCalled.Add(1)
			return create(context.Background())
		},
	}))

	session := connect(t, srv, c)
	_, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "premium"})

	require.Error(t, err)
	assert.True(t, errors.Is(err, client.ErrPaymentDeclined), "error must match ErrPaymentDeclined, got: %v", err)
	assert.Equal(t, int32(0), outerMethod.calls.Load(), "outer method must not create a credential")
	assert.Equal(t, int32(0), outerHookCalled.Load(), "outer OnChallenge hook must not be called")
	assert.Equal(t, int32(0), innerMethod.calls.Load(), "inner method must not create a credential (declined before)")

	// The error must NOT be treated as a payment-required error by the
	// outer layer: IsPaymentRequiredError must return false.
	assert.False(t, mcpclient.IsPaymentRequiredError(err),
		"a declined payment must not look like a payment-required answer")

	// errors.As must NOT find a *jsonrpc.Error through the wrapped error.
	var wireErr *jsonrpc.Error
	assert.False(t, errors.As(err, &wireErr),
		"*jsonrpc.Error must be hidden from errors.As so outer layers cannot retry")
}

// originRefusingMethod matches "test"/"charge" but always refuses the origin.
type originRefusingMethod struct {
	calls atomic.Int32
}

func (m *originRefusingMethod) Name() string   { return "test" }
func (m *originRefusingMethod) Intent() string { return "charge" }
func (m *originRefusingMethod) CreateCredential(_ context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	m.calls.Add(1)
	return challenge.NewCredential(map[string]any{"token": "refused"}), nil
}

// ValidateOrigin implements client.OriginValidator, refusing every origin.
func (m *originRefusingMethod) ValidateOrigin(_ *url.URL, _ *mpp.Challenge) error {
	return errors.New("origin refused for testing")
}

// TestStackedMiddleware_InnerOriginRefusalBlocksOuter installs two layers;
// the inner layer's origin check rejects every challenge. The outer layer
// must not pay.
func TestStackedMiddleware_InnerOriginRefusalBlocksOuter(t *testing.T) {
	serverMethod := &testMethod{}
	payment := newPayment(t, serverMethod)
	srv := newServer(chargeHandler(payment))

	outerMethod := &trackingMethod{token: "outer"}

	c := mcp.NewClient(&mcp.Implementation{Name: "stacked-origin", Version: "1.0.0"}, nil)

	// Inner layer: method refuses every origin.
	inner := &originRefusingMethod{}
	c.AddSendingMiddleware(mcpclient.Middleware(mcpclient.Config{
		Methods: []client.Method{inner},
	}))

	// Outer layer: would pay, but must never be reached.
	c.AddSendingMiddleware(mcpclient.Middleware(mcpclient.Config{
		Methods: []client.Method{outerMethod},
	}))

	session := connect(t, srv, c)
	_, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "premium"})

	require.Error(t, err)
	assert.Equal(t, int32(0), inner.calls.Load(), "inner method must not create a credential (origin refused)")
	assert.Equal(t, int32(0), outerMethod.calls.Load(), "outer method must not create a credential after inner origin refusal")
	assert.False(t, mcpclient.IsPaymentRequiredError(err),
		"an origin-refused payment must not look like a payment-required answer")

	var wireErr *jsonrpc.Error
	assert.False(t, errors.As(err, &wireErr),
		"*jsonrpc.Error must be hidden from errors.As after origin refusal")
}

// wrongNameMethod is a client method whose name never matches the server's
// "test" challenges.
type wrongNameMethod struct {
	calls atomic.Int32
}

func (m *wrongNameMethod) Name() string   { return "nonexistent" }
func (m *wrongNameMethod) Intent() string { return "charge" }
func (m *wrongNameMethod) CreateCredential(_ context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	m.calls.Add(1)
	return challenge.NewCredential(map[string]any{"token": "wrong"}), nil
}

// TestStackedMiddleware_InnerNoMethodBlocksOuter installs two layers; the
// inner layer has no method matching the server's challenge. The outer layer
// must not pay.
func TestStackedMiddleware_InnerNoMethodBlocksOuter(t *testing.T) {
	serverMethod := &testMethod{}
	payment := newPayment(t, serverMethod)
	srv := newServer(chargeHandler(payment))

	inner := &wrongNameMethod{}
	outerMethod := &trackingMethod{token: "outer"}

	c := mcp.NewClient(&mcp.Implementation{Name: "stacked-nomatch", Version: "1.0.0"}, nil)

	// Inner layer: a method with a different name so it can't match the
	// server's "test.charge" challenge.
	c.AddSendingMiddleware(mcpclient.Middleware(mcpclient.Config{
		Methods: []client.Method{inner},
	}))

	// Outer layer: would pay with the right method, but must never be reached.
	c.AddSendingMiddleware(mcpclient.Middleware(mcpclient.Config{
		Methods: []client.Method{outerMethod},
	}))

	session := connect(t, srv, c)
	_, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "premium"})

	require.Error(t, err)
	assert.Equal(t, int32(0), inner.calls.Load(), "wrong-name method must not create a credential")
	assert.Equal(t, int32(0), outerMethod.calls.Load(), "outer method must not create a credential when inner has no match")
	assert.False(t, mcpclient.IsPaymentRequiredError(err),
		"a no-method error must not look like a payment-required answer")

	var wireErr *jsonrpc.Error
	assert.False(t, errors.As(err, &wireErr),
		"*jsonrpc.Error must be hidden from errors.As after no-method refusal")
}
