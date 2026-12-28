package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/client"
	mcpclient "github.com/tempoxyz/mpp-go/pkg/mcp/client"
	mcpserver "github.com/tempoxyz/mpp-go/pkg/mcp/server"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
)

const (
	realm     = "example.test"
	secretKey = "test-secret-key-test-secret-key-32"
)

// testMethod settles a "test" charge when the Credential's token is "valid"
// and records the currency of every verification attempt.
type testMethod struct {
	mu              sync.Mutex
	payments        []string
	verificationErr error
}

func (m *testMethod) Name() string { return "test" }

func (m *testMethod) Intents() map[string]server.Intent {
	intent, err := server.NewIntent("charge", server.IntentHooks{
		Broadcast: func(_ context.Context, credential *mpp.Credential, request map[string]any) (*mpp.Receipt, error) {
			currency, _ := request["currency"].(string)
			m.mu.Lock()
			m.payments = append(m.payments, currency)
			m.mu.Unlock()
			if m.verificationErr != nil {
				return nil, m.verificationErr
			}
			if credential.Payload["token"] != "valid" {
				return nil, mpp.ErrVerificationFailed("Payment was declined")
			}
			return mpp.Success("test", currency), nil
		},
	})
	if err != nil {
		panic(err)
	}
	return map[string]server.Intent{"charge": intent}
}

func (m *testMethod) recorded() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.payments...)
}

// testClientMethod pays "test" charges with a fixed token.
type testClientMethod struct {
	token   string
	mu      sync.Mutex
	created []string
}

func (m *testClientMethod) Name() string   { return "test" }
func (m *testClientMethod) Intent() string { return "charge" }

func (m *testClientMethod) CreateCredential(_ context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	m.mu.Lock()
	m.created = append(m.created, challenge.Request["currency"].(string))
	m.mu.Unlock()
	return challenge.NewCredential(map[string]any{"token": m.token}), nil
}

func (m *testClientMethod) credentials() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.created...)
}

func newPayment(t *testing.T, method *testMethod) *server.Mpp {
	t.Helper()
	payment, err := server.New(method, realm, secretKey)
	require.NoError(t, err)
	return payment
}

func newServer(handler mcp.ToolHandler) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "paid", Version: "1.0.0"}, nil)
	srv.AddTool(&mcp.Tool{Name: "premium", InputSchema: map[string]any{"type": "object"}}, handler)
	return srv
}

// chargeHandler charges 1 in currency A, the way mppx's docs show it.
func chargeHandler(payment *server.Mpp) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		res, err := mcpserver.Charge(ctx, payment, req, server.ChargeParams{Amount: "1", Currency: "A"})
		if err != nil {
			return nil, err
		}
		if res.IsChallenge() {
			return nil, res.Challenge
		}
		return res.WithReceipt(&mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "paid"}},
			Meta:    mcp.Meta{"trace": "kept"},
		}), nil
	}
}

func connect(t *testing.T, srv *mcp.Server, c *mcp.Client) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSession.Close() })
	session, err := c.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func newClient() *mcp.Client {
	return mcp.NewClient(&mcp.Implementation{Name: "payer", Version: "1.0.0"}, nil)
}

func paymentData(t *testing.T, err error) (*jsonrpc.Error, mpp.MCPPaymentRequiredData) {
	t.Helper()
	var wireErr *jsonrpc.Error
	require.ErrorAs(t, err, &wireErr)
	var data mpp.MCPPaymentRequiredData
	require.NoError(t, json.Unmarshal(wireErr.Data, &data))
	return wireErr, data
}

func callPremium(ctx context.Context, session *mcp.ClientSession, meta mcp.Meta) (*mcp.CallToolResult, error) {
	return session.CallTool(ctx, &mcp.CallToolParams{Name: "premium", Meta: meta})
}

func TestChargeIssuesChallengeError(t *testing.T) {
	method := &testMethod{}
	session := connect(t, newServer(chargeHandler(newPayment(t, method))), newClient())

	_, err := callPremium(context.Background(), session, nil)

	wireErr, data := paymentData(t, err)
	assert.EqualValues(t, mpp.MCPPaymentRequiredCode, wireErr.Code)
	assert.Equal(t, "Payment is required to access this resource", wireErr.Message)
	assert.Equal(t, 402, data.HTTPStatus)
	require.Len(t, data.Challenges, 1)
	assert.Equal(t, realm, data.Challenges[0].Realm)
	assert.Equal(t, "A", data.Challenges[0].Request["currency"])
	assert.Equal(t, string(mpp.ErrorTypePaymentRequired), data.Problem["type"])
	assert.Equal(t, data.Challenges[0].ID, data.Problem["challengeId"])
	assert.True(t, mcpclient.IsPaymentRequiredError(err))
	assert.Empty(t, method.recorded())
}

func TestWrappedClientPaysAndReadsReceipt(t *testing.T) {
	method := &testMethod{}
	payer := &testClientMethod{token: "valid"}
	c := mcpclient.Wrap(newClient(), mcpclient.Config{Methods: []client.Method{payer}})
	session := connect(t, newServer(chargeHandler(newPayment(t, method))), c)

	result, err := callPremium(context.Background(), session, mcp.Meta{"trace": "sent"})
	require.NoError(t, err)

	require.Len(t, result.Content, 1)
	assert.Equal(t, "paid", result.Content[0].(*mcp.TextContent).Text)
	assert.Equal(t, "kept", result.Meta["trace"])
	receipt, err := mcpclient.Receipt(result)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	assert.Equal(t, "success", receipt.Status)
	assert.Equal(t, "test", receipt.Method)
	assert.Equal(t, "A", receipt.Reference)
	assert.NotEmpty(t, receipt.ChallengeID)
	assert.Equal(t, []string{"A"}, method.recorded())
	assert.Equal(t, []string{"A"}, payer.credentials())
}

func TestTypedToolHandlerReturnsChallengeError(t *testing.T) {
	method := &testMethod{}
	payment := newPayment(t, method)
	srv := mcp.NewServer(&mcp.Implementation{Name: "paid", Version: "1.0.0"}, nil)
	type input struct {
		Query string `json:"query"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "premium"}, func(ctx context.Context, req *mcp.CallToolRequest, in input) (*mcp.CallToolResult, any, error) {
		res, err := mcpserver.Charge(ctx, payment, req, server.ChargeParams{Amount: "1", Currency: "A"})
		if err != nil {
			return nil, nil, err
		}
		if res.IsChallenge() {
			return nil, nil, res.Challenge
		}
		return res.WithReceipt(&mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: in.Query}}}), nil, nil
	})
	payer := &testClientMethod{token: "valid"}
	session := connect(t, srv, mcpclient.Wrap(newClient(), mcpclient.Config{Methods: []client.Method{payer}}))

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "premium",
		Arguments: map[string]any{"query": "hello"},
	})
	require.NoError(t, err)
	assert.Equal(t, "hello", result.Content[0].(*mcp.TextContent).Text)
	receipt, err := mcpclient.Receipt(result)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	assert.Equal(t, []string{"A"}, method.recorded())
}

func TestRejectedCredentialKeepsVerificationFailedCode(t *testing.T) {
	method := &testMethod{}
	payer := &testClientMethod{token: "declined"}
	c := mcpclient.Wrap(newClient(), mcpclient.Config{Methods: []client.Method{payer}})
	session := connect(t, newServer(chargeHandler(newPayment(t, method))), c)

	_, err := callPremium(context.Background(), session, nil)

	wireErr, data := paymentData(t, err)
	assert.EqualValues(t, mpp.MCPPaymentVerificationFailedCode, wireErr.Code)
	assert.Equal(t, 402, data.HTTPStatus)
	require.Len(t, data.Challenges, 1)
	require.NotNil(t, data.Problem)
	assert.EqualValues(t, 402, data.Problem["status"])
	assert.Equal(t, string(mpp.ErrorTypeVerificationFailed), data.Problem["type"])
	assert.Equal(t, data.Challenges[0].ID, data.Problem["challengeId"])
	// The client retries at most three times and, like mppx's MCP client and
	// the HTTP Transport, signs a new Credential for each rejected one.
	assert.Equal(t, []string{"A", "A", "A"}, method.recorded())
	assert.Equal(t, []string{"A", "A", "A"}, payer.credentials())
}

func TestMalformedCredentialUsesInvalidParamsCode(t *testing.T) {
	method := &testMethod{}
	session := connect(t, newServer(chargeHandler(newPayment(t, method))), newClient())

	noRealm := map[string]any{"id": "x", "method": "test", "intent": "charge", "request": "e30"}
	nullRealm := map[string]any{"id": "x", "realm": nil, "method": "test", "intent": "charge", "request": "e30"}
	for _, value := range []any{
		"invalid",
		map[string]any{"challenge": map[string]any{}},
		nil,
		map[string]any{"challenge": noRealm, "payload": map[string]any{}},
		map[string]any{"challenge": nullRealm, "payload": map[string]any{}},
	} {
		_, err := callPremium(context.Background(), session, mcp.Meta{mpp.MCPCredentialMetaKey: value})

		wireErr, data := paymentData(t, err)
		assert.EqualValues(t, mpp.MCPInvalidParamsCode, wireErr.Code, "value %v", value)
		require.Len(t, data.Challenges, 1)
		assert.Equal(t, string(mpp.ErrorTypeMalformedCredential), data.Problem["type"])
	}
	assert.Empty(t, method.recorded())
}

func composeHandler(configs ...server.ComposeConfig) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		res, err := mcpserver.Compose(ctx, req, configs...)
		if err != nil {
			return nil, err
		}
		if res.IsChallenge() {
			return nil, res.Challenge
		}
		return res.WithReceipt(&mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "paid"}}}), nil
	}
}

func TestComposeOffersAllAndSettlesOnlyChosenOffer(t *testing.T) {
	method := &testMethod{}
	payment := newPayment(t, method)
	srv := newServer(composeHandler(
		server.ComposeConfig{Mpp: payment, Params: server.ChargeParams{Amount: "1", Currency: "A"}},
		server.ComposeConfig{Mpp: payment, Params: server.ChargeParams{Amount: "1", Currency: "B"}},
	))

	_, err := callPremium(context.Background(), connect(t, srv, newClient()), nil)
	_, data := paymentData(t, err)
	require.Len(t, data.Challenges, 2)
	assert.Equal(t, "A", data.Challenges[0].Request["currency"])
	assert.Equal(t, "B", data.Challenges[1].Request["currency"])

	payer := &testClientMethod{token: "valid"}
	c := mcpclient.Wrap(newClient(), mcpclient.Config{
		Methods: []client.Method{payer},
		OrderChallenges: func(_ context.Context, candidates []client.ChallengeCandidate) ([]client.ChallengeCandidate, error) {
			return candidates[1:], nil
		},
	})
	result, err := callPremium(context.Background(), connect(t, srv, c), nil)
	require.NoError(t, err)
	receipt, err := mcpclient.Receipt(result)
	require.NoError(t, err)
	assert.Equal(t, "B", receipt.Reference)
	assert.Equal(t, []string{"B"}, method.recorded())
}

func TestComposeRejectionAnswersWithTheEchoedOffer(t *testing.T) {
	method := &testMethod{}
	payment := newPayment(t, method)
	srv := newServer(composeHandler(
		server.ComposeConfig{Mpp: payment, Params: server.ChargeParams{Amount: "1", Currency: "A"}},
		server.ComposeConfig{Mpp: payment, Params: server.ChargeParams{Amount: "1", Currency: "B"}},
	))
	session := connect(t, srv, newClient())
	_, err := callPremium(context.Background(), session, nil)
	_, offered := paymentData(t, err)

	credential := offered.Challenges[1].NewCredential(map[string]any{"token": "declined"})
	_, err = callPremium(context.Background(), session, mcp.Meta{mpp.MCPCredentialMetaKey: credential})

	wireErr, data := paymentData(t, err)
	assert.EqualValues(t, mpp.MCPPaymentVerificationFailedCode, wireErr.Code)
	require.Len(t, data.Challenges, 1)
	assert.Equal(t, "B", data.Challenges[0].Request["currency"])
	assert.Equal(t, []string{"B"}, method.recorded())
}

func TestClientPaysChallengeInToolResultMeta(t *testing.T) {
	method := &testMethod{}
	payment := newPayment(t, method)
	srv := newServer(func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		res, err := mcpserver.Charge(ctx, payment, req, server.ChargeParams{Amount: "1", Currency: "A"})
		if err != nil {
			return nil, err
		}
		if res.IsChallenge() {
			// Some servers report payment-required as a tool result.
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "payment required"}},
				IsError: true,
				Meta:    mcp.Meta{mpp.MCPPaymentRequiredMetaKey: json.RawMessage(res.Challenge.Data)},
			}, nil
		}
		return res.WithReceipt(nil), nil
	})
	payer := &testClientMethod{token: "valid"}
	session := connect(t, srv, mcpclient.Wrap(newClient(), mcpclient.Config{Methods: []client.Method{payer}}))

	result, err := callPremium(context.Background(), session, nil)
	require.NoError(t, err)
	assert.False(t, result.IsError)
	receipt, err := mcpclient.Receipt(result)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	assert.Equal(t, []string{"A"}, method.recorded())
}

func TestApprovalHook(t *testing.T) {
	method := &testMethod{}
	payer := &testClientMethod{token: "valid"}
	var asked []string
	c := mcpclient.Wrap(newClient(), mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(_ context.Context, challenge *mpp.Challenge, _ func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			asked = append(asked, challenge.ID)
			return nil, mcpclient.ErrPaymentDeclined
		},
	})
	session := connect(t, newServer(chargeHandler(newPayment(t, method))), c)

	_, err := callPremium(context.Background(), session, nil)
	require.ErrorIs(t, err, mcpclient.ErrPaymentDeclined)
	assert.Len(t, asked, 1)
	assert.Empty(t, payer.credentials())

	// A per-call nil hook pays without asking.
	ctx := mcpclient.WithOnChallenge(context.Background(), nil)
	_, err = callPremium(ctx, session, nil)
	require.NoError(t, err)
	assert.Len(t, asked, 1)

	hookErr := errors.New("wallet locked")
	ctx = mcpclient.WithOnChallenge(context.Background(), func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
		return nil, hookErr
	})
	_, err = callPremium(ctx, session, nil)
	require.ErrorIs(t, err, hookErr)
	assert.Equal(t, []string{"A"}, method.recorded())
}

func TestCancelDuringApprovalCreatesNoCredential(t *testing.T) {
	method := &testMethod{}
	payer := &testClientMethod{token: "valid"}
	reason := errors.New("canceled during approval")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	c := mcpclient.Wrap(newClient(), mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			cancel(reason)
			return nil, nil
		},
	})
	session := connect(t, newServer(chargeHandler(newPayment(t, method))), c)

	_, err := callPremium(ctx, session, nil)
	require.ErrorIs(t, err, reason)
	assert.Empty(t, payer.credentials())
	assert.Empty(t, method.recorded())
}

func TestNoCompatibleMethod(t *testing.T) {
	method := &testMethod{}
	other := &otherClientMethod{}
	c := mcpclient.Wrap(newClient(), mcpclient.Config{Methods: []client.Method{other}})
	session := connect(t, newServer(chargeHandler(newPayment(t, method))), c)

	_, err := callPremium(context.Background(), session, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server offers: test.charge; client has: other.charge")
	assert.True(t, mcpclient.IsPaymentRequiredError(err), "the server's error stays reachable")
}

func TestWrapAgainReplacesConfig(t *testing.T) {
	method := &testMethod{}
	declined := &testClientMethod{token: "declined"}
	valid := &testClientMethod{token: "valid"}
	c := newClient()
	mcpclient.Wrap(c, mcpclient.Config{Methods: []client.Method{declined}})
	session := connect(t, newServer(chargeHandler(newPayment(t, method))), c)
	mcpclient.Wrap(c, mcpclient.Config{Methods: []client.Method{valid}})

	_, err := callPremium(context.Background(), session, nil)
	require.NoError(t, err)
	assert.Empty(t, declined.credentials())
	assert.Equal(t, []string{"A"}, valid.credentials())
	assert.Equal(t, []string{"A"}, method.recorded())
}

func TestUnpaidToolsAreUntouched(t *testing.T) {
	srv := newServer(func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "bad input"}
	})
	payer := &testClientMethod{token: "valid"}
	session := connect(t, srv, mcpclient.Wrap(newClient(), mcpclient.Config{Methods: []client.Method{payer}}))

	_, err := callPremium(context.Background(), session, nil)
	var wireErr *jsonrpc.Error
	require.ErrorAs(t, err, &wireErr)
	assert.EqualValues(t, jsonrpc.CodeInvalidParams, wireErr.Code)
	assert.Empty(t, payer.credentials())
}

// tokenSequenceMethod pays with the next token on each credential it creates.
type tokenSequenceMethod struct {
	testClientMethod
	tokens []string
}

func (m *tokenSequenceMethod) CreateCredential(ctx context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	m.mu.Lock()
	token := m.tokens[len(m.created)]
	m.mu.Unlock()
	m.token = token
	return m.testClientMethod.CreateCredential(ctx, challenge)
}

// invalidPayloadMethod rejects "stale" payloads as invalid and settles "valid" ones.
type invalidPayloadMethod struct{ testMethod }

func (m *invalidPayloadMethod) Intents() map[string]server.Intent {
	intent, err := server.NewIntent("charge", server.IntentHooks{
		Broadcast: func(_ context.Context, credential *mpp.Credential, request map[string]any) (*mpp.Receipt, error) {
			if credential.Payload["token"] == "stale" {
				return nil, mpp.ErrInvalidPayload("stale transaction")
			}
			return mpp.Success("test", request["currency"].(string)), nil
		},
	})
	if err != nil {
		panic(err)
	}
	return map[string]server.Intent{"charge": intent}
}

// The server answers an invalid payload with -32602 and an invalid-payload
// problem re-offering the same Challenge: the client creates a new Credential.
func TestInvalidPayloadRecreatesCredential(t *testing.T) {
	payment, err := server.New(&invalidPayloadMethod{}, realm, secretKey)
	require.NoError(t, err)
	payer := &tokenSequenceMethod{tokens: []string{"stale", "valid"}}
	session := connect(t, newServer(chargeHandler(payment)), mcpclient.Wrap(newClient(), mcpclient.Config{Methods: []client.Method{payer}}))

	result, err := callPremium(context.Background(), session, nil)
	require.NoError(t, err)
	receipt, err := mcpclient.Receipt(result)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	assert.Len(t, payer.credentials(), 2)
}

// zeroTempoChallengeServer offers a zero-amount tempo/charge Challenge for
// challengeRealm on every call, like a server relaying another realm's proof.
func zeroTempoChallengeServer(t *testing.T, challengeRealm string) *mcp.Server {
	t.Helper()
	challenge := mpptest.NewChallenge(secretKey, challengeRealm, "tempo", "charge", map[string]any{"amount": "0", "currency": "0x20c0"}, mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)))
	data, err := json.Marshal(mpp.MCPPaymentRequiredData{HTTPStatus: 402, Challenges: []*mpp.Challenge{challenge}})
	require.NoError(t, err)
	return newServer(func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, &jsonrpc.Error{Code: mpp.MCPPaymentRequiredCode, Message: "Payment Required", Data: data}
	})
}

type tempoProofMethod struct{ testClientMethod }

func (m *tempoProofMethod) Name() string { return "tempo" }

func TestZeroAmountTempoProofRefusedWithoutOriginValidator(t *testing.T) {
	refused := &tempoProofMethod{}
	session := connect(t, zeroTempoChallengeServer(t, "victim.example"), mcpclient.Wrap(newClient(), mcpclient.Config{Methods: []client.Method{refused}}))
	_, err := callPremium(context.Background(), session, nil)
	require.ErrorContains(t, err, "refusing to sign Tempo proof")
	assert.Empty(t, refused.credentials())

}

type otherClientMethod struct{}

func (otherClientMethod) Name() string   { return "other" }
func (otherClientMethod) Intent() string { return "charge" }
func (otherClientMethod) CreateCredential(context.Context, *mpp.Challenge) (*mpp.Credential, error) {
	return nil, errors.New("unexpected payment")
}

func TestUnknownSettlementStopsAutomaticMCPPayment(t *testing.T) {
	for _, status := range []int{402, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			unknown := mpp.ErrPaymentOutcomeUnknown("settled-challenge")
			unknown.Status = status
			method := &testMethod{verificationErr: fmt.Errorf("relay: %w", unknown)}
			payer := &testClientMethod{token: "valid"}
			c := mcpclient.Wrap(newClient(), mcpclient.Config{Methods: []client.Method{payer}})
			session := connect(t, newServer(chargeHandler(newPayment(t, method))), c)
			result, err := callPremium(context.Background(), session, nil)
			require.Nil(t, result)
			// The server's answer offers no Challenge: the sent Credential
			// is still the one to reconcile.
			require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
			var reconciliation *mcpclient.ReconciliationError
			require.ErrorAs(t, err, &reconciliation)
			assert.Equal(t, "valid", reconciliation.Credential.Payload["token"])
			_, data := paymentData(t, err)
			assert.Equal(t, status, data.HTTPStatus)
			assert.Empty(t, data.Challenges)
			assert.Equal(t, string(mpp.ErrorTypePaymentOutcomeUnknown), data.Problem["type"])
			assert.Len(t, payer.credentials(), 1)
			assert.Equal(t, []string{"A", "A", "A"}, method.recorded(), "only the same Credential is sent again, up to the limit")
		})
	}
}

// A hash credential represents a transfer already submitted while creating it.
type hashClientMethod struct{ testClientMethod }

func (m *hashClientMethod) CreateCredential(ctx context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	credential, err := m.testClientMethod.CreateCredential(ctx, challenge)
	if err == nil {
		credential.Payload["type"] = "hash"
		credential.Payload["hash"] = "0xsettled"
	}
	return credential, err
}

func TestHashPaymentRetriesNeverCreateReplacementTransfers(t *testing.T) {
	for _, test := range []struct {
		name      string
		change    bool
		code      int64
		problem   string
		wantCalls int
	}{
		{"expired fresh challenge", true, mpp.MCPPaymentVerificationFailedCode, string(mpp.ErrorTypePaymentExpired), 2},
		{"fresh challenge", true, mpp.MCPPaymentRequiredCode, string(mpp.ErrorTypePaymentRequired), 2},
		{"invalid hash payload", false, mpp.MCPInvalidParamsCode, string(mpp.ErrorTypeInvalidPayload), 2},
		{"same challenge reuses proof", false, mpp.MCPPaymentRequiredCode, string(mpp.ErrorTypePaymentRequired), 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			payer := &hashClientMethod{testClientMethod: testClientMethod{token: "valid"}}
			calls, approvals := 0, 0
			handler := func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				calls++
				id := "original"
				if test.change && calls > 1 {
					id = "replacement"
				}
				challenge := &mpp.Challenge{ID: id, Realm: realm, Method: "test", Intent: "charge", Request: map[string]any{"currency": "A", "amount": "1"}}
				data, err := json.Marshal(mpp.MCPPaymentRequiredData{HTTPStatus: 402, Challenges: []*mpp.Challenge{challenge}, Problem: map[string]any{"type": test.problem}})
				require.NoError(t, err)
				return nil, &jsonrpc.Error{Code: test.code, Message: "payment required", Data: data}
			}
			session := connect(t, newServer(handler), mcpclient.Wrap(newClient(), mcpclient.Config{
				Methods: []client.Method{payer},
				OnChallenge: func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
					approvals++
					return nil, nil
				},
			}))
			_, err := callPremium(context.Background(), session, nil)
			require.Error(t, err)
			assert.Len(t, payer.credentials(), 1)
			assert.Equal(t, 1, approvals)
			assert.Equal(t, test.wantCalls, calls)
			require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
			var reconciliation *mcpclient.ReconciliationError
			require.ErrorAs(t, err, &reconciliation)
			assert.Equal(t, "0xsettled", reconciliation.Credential.Payload["hash"])
			var serverErr *jsonrpc.Error
			require.ErrorAs(t, err, &serverErr)
		})
	}
}

func TestCallerSuppliedHashNeverCreatesReplacementTransfer(t *testing.T) {
	for _, wireObject := range []bool{false, true} {
		t.Run(fmt.Sprint(wireObject), func(t *testing.T) {
			payer := &hashClientMethod{testClientMethod: testClientMethod{token: "valid"}}
			approvals := 0
			challenge := &mpp.Challenge{ID: "original", Realm: realm, Method: "test", Intent: "charge", Request: map[string]any{"currency": "A", "amount": "1"}}
			credential := &mpp.Credential{Challenge: challenge.ToEcho(), Payload: map[string]any{"type": "hash", "hash": "0xalreadybroadcast"}}
			var value any = credential
			if wireObject {
				raw, err := json.Marshal(credential)
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(raw, &value))
			}
			srv := newServer(func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				fresh := *challenge
				fresh.ID = "replacement"
				data, err := json.Marshal(mpp.MCPPaymentRequiredData{HTTPStatus: 402, Challenges: []*mpp.Challenge{&fresh}})
				require.NoError(t, err)
				return nil, &jsonrpc.Error{Code: mpp.MCPPaymentRequiredCode, Message: "payment required", Data: data}
			})
			session := connect(t, srv, mcpclient.Wrap(newClient(), mcpclient.Config{
				Methods: []client.Method{payer},
				OnChallenge: func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
					approvals++
					return nil, nil
				},
			}))
			_, err := callPremium(context.Background(), session, mcp.Meta{mpp.MCPCredentialMetaKey: value})
			require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
			var reconciliation *mcpclient.ReconciliationError
			require.ErrorAs(t, err, &reconciliation)
			assert.Equal(t, "0xalreadybroadcast", reconciliation.Credential.Payload["hash"])
			assert.Empty(t, payer.credentials())
			assert.Zero(t, approvals)
		})
	}
}

func TestHashPaymentPreservesReconciliationAfterFailure(t *testing.T) {
	fresh, err := json.Marshal(mpp.MCPPaymentRequiredData{HTTPStatus: 402, Challenges: []*mpp.Challenge{
		{ID: "replacement", Realm: realm, Method: "test", Intent: "charge", Request: map[string]any{"currency": "A", "amount": "1"}},
	}})
	require.NoError(t, err)
	freshAnswer := &jsonrpc.Error{Code: mpp.MCPPaymentRequiredCode, Message: "payment required", Data: fresh}
	for _, supplied := range []bool{false, true} {
		for _, failure := range []struct {
			name string
			err  error
		}{
			{"internal", &jsonrpc.Error{Code: -32603, Message: "internal error"}},
			{"payment without challenge", &jsonrpc.Error{Code: mpp.MCPPaymentVerificationFailedCode, Message: "unknown outcome", Data: json.RawMessage(`{"httpStatus":500,"challenges":[]}`)}},
			{"transport", errors.New("connection closed")},
			{"declined", fmt.Errorf("over budget: %w", mcpclient.ErrPaymentDeclined)},
			{"declined with the server's answer", fmt.Errorf("%w: %w", mcpclient.ErrPaymentDeclined, freshAnswer)},
			{"no compatible method with the server's answer", fmt.Errorf("%w: %w", client.ErrNoMethodFound, freshAnswer)},
			{"success", nil},
		} {
			t.Run(fmt.Sprintf("%s/supplied=%t", failure.name, supplied), func(t *testing.T) {
				payer := &hashClientMethod{testClientMethod: testClientMethod{token: "valid"}}
				challenge := &mpp.Challenge{ID: "original", Realm: realm, Method: "test", Intent: "charge", Request: map[string]any{"currency": "A", "amount": "1"}}
				params := &mcp.CallToolParams{Name: "premium"}
				if supplied {
					params.Meta = mcp.Meta{mpp.MCPCredentialMetaKey: &mpp.Credential{Challenge: challenge.ToEcho(), Payload: map[string]any{"type": "hash", "hash": "0xsettled"}}}
				}
				calls := 0
				result := &mcp.CallToolResult{}
				handler := mcpclient.Middleware(mcpclient.Config{Methods: []client.Method{payer}})(func(context.Context, string, mcp.Request) (mcp.Result, error) {
					calls++
					if !supplied && calls == 1 {
						data, err := json.Marshal(mpp.MCPPaymentRequiredData{HTTPStatus: 402, Challenges: []*mpp.Challenge{challenge}})
						require.NoError(t, err)
						return nil, &jsonrpc.Error{Code: mpp.MCPPaymentRequiredCode, Message: "payment required", Data: data}
					}
					return result, failure.err
				})
				got, err := handler(context.Background(), "tools/call", &mcp.ClientRequest[mcp.Params]{Session: new(mcp.ClientSession), Params: params})
				assert.Same(t, result, got)
				if failure.err == nil {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
					require.ErrorIs(t, err, failure.err)
					var reconciliation *mcpclient.ReconciliationError
					require.ErrorAs(t, err, &reconciliation)
					assert.Equal(t, "0xsettled", reconciliation.Credential.Payload["hash"])
				}
				if supplied {
					assert.Equal(t, 1, calls)
					assert.Empty(t, payer.credentials())
				} else {
					assert.Equal(t, 2, calls)
					assert.Len(t, payer.credentials(), 1)
				}
			})
		}
	}
}

// The HTTP client a Streamable HTTP session sends with may itself pay HTTP 402
// answers. When it refuses one that answers the paid tool call, the tool's
// hash payment was already made: the call keeps that Credential to reconcile.
func TestHashPaymentPreservesReconciliationWhenHTTPClientRefuses(t *testing.T) {
	for _, test := range []struct {
		name    string
		methods []client.Method
		want    error
	}{
		{"no compatible method", []client.Method{&otherClientMethod{}}, client.ErrNoMethodFound},
		{"declined", []client.Method{&testClientMethod{token: "valid"}}, client.ErrPaymentDeclined},
	} {
		t.Run(test.name, func(t *testing.T) {
			method := &testMethod{}
			srv := newServer(chargeHandler(newPayment(t, method)))
			tools := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
			// The gateway in front of the server charges for paid tool calls.
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if bytes.Contains(body, []byte(mpp.MCPCredentialMetaKey)) {
					server.WritePaymentResponse(w, mpp.ErrPaymentRequired(realm, ""),
						mpptest.NewChallenge(secretKey, realm, "test", "charge", map[string]any{"amount": "1", "currency": "gateway"}))
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				tools.ServeHTTP(w, r)
			}))
			t.Cleanup(gateway.Close)

			httpClient, err := client.NewHTTPClient(test.methods, client.WithOnChallenge(
				func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
					return nil, errors.New("over budget")
				}))
			require.NoError(t, err)
			payer := &hashClientMethod{testClientMethod: testClientMethod{token: "valid"}}
			c := mcpclient.Wrap(newClient(), mcpclient.Config{Methods: []client.Method{payer}})
			session, err := mcpclient.Connect(context.Background(), c, &mcp.StreamableClientTransport{
				Endpoint: gateway.URL, HTTPClient: httpClient, DisableStandaloneSSE: true,
			}, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = session.Close() })

			_, err = callPremium(context.Background(), session, nil)
			require.ErrorIs(t, err, test.want)
			assert.Equal(t, []string{"A"}, payer.credentials(), "exactly one payment")
			assert.Empty(t, method.recorded(), "the paid call did not reach the server")
			require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
			var reconciliation *mcpclient.ReconciliationError
			require.ErrorAs(t, err, &reconciliation)
			assert.Equal(t, "0xsettled", reconciliation.Credential.Payload["hash"])
		})
	}
}

// A replay is answered with 402 invalid-challenge and a fresh Challenge. The
// Credential the client sent may already have settled, so paying the fresh
// Challenge would pay twice: the client stops for reconciliation instead.
func TestReplayedCredentialNeverPaysFreshChallenge(t *testing.T) {
	method := &testMethod{verificationErr: mpp.ErrCredentialReplayed("transaction hash already used")}
	payer := &testClientMethod{token: "valid"}
	approvals := 0
	session := connect(t, newServer(chargeHandler(newPayment(t, method))), mcpclient.Wrap(newClient(), mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			approvals++
			return nil, nil
		},
	}))
	result, err := callPremium(context.Background(), session, nil)
	require.Nil(t, result)
	require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
	var reconciliation *mcpclient.ReconciliationError
	require.ErrorAs(t, err, &reconciliation)
	assert.Equal(t, "valid", reconciliation.Credential.Payload["token"])
	_, data := paymentData(t, err)
	assert.Equal(t, string(mpp.ErrorTypeInvalidChallenge), data.Problem["type"])
	assert.NotEmpty(t, data.Challenges, "the server offers a fresh Challenge")
	assert.Len(t, payer.credentials(), 1, "the fresh Challenge must not be paid")
	assert.Len(t, method.recorded(), 1)
	assert.Equal(t, 1, approvals)
}

func TestCallerSuppliedTransactionReplayNeverPaysFreshChallenge(t *testing.T) {
	payer := &testClientMethod{token: "valid"}
	approvals := 0
	challenge := &mpp.Challenge{ID: "original", Realm: realm, Method: "test", Intent: "charge", Request: map[string]any{"currency": "A", "amount": "1"}}
	credential := &mpp.Credential{Challenge: challenge.ToEcho(), Payload: map[string]any{"type": "transaction", "signature": "0x76settled"}}
	srv := newServer(func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		fresh := *challenge
		fresh.ID = "replacement"
		data, err := json.Marshal(mpp.MCPPaymentRequiredData{
			HTTPStatus: 402,
			Challenges: []*mpp.Challenge{&fresh},
			Problem:    map[string]any{"type": string(mpp.ErrorTypeInvalidChallenge)},
		})
		require.NoError(t, err)
		return nil, &jsonrpc.Error{Code: mpp.MCPPaymentVerificationFailedCode, Message: "credential has already been used", Data: data}
	})
	session := connect(t, srv, mcpclient.Wrap(newClient(), mcpclient.Config{
		Methods: []client.Method{payer},
		OnChallenge: func(context.Context, *mpp.Challenge, func(context.Context) (*mpp.Credential, error)) (*mpp.Credential, error) {
			approvals++
			return nil, nil
		},
	}))
	_, err := callPremium(context.Background(), session, mcp.Meta{mpp.MCPCredentialMetaKey: credential})
	require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
	var reconciliation *mcpclient.ReconciliationError
	require.ErrorAs(t, err, &reconciliation)
	assert.Equal(t, "0x76settled", reconciliation.Credential.Payload["signature"])
	var serverErr *jsonrpc.Error
	require.ErrorAs(t, err, &serverErr)
	assert.Empty(t, payer.credentials())
	assert.Zero(t, approvals)
}

// zoneClientMethod pays "test" charges with a zone credential, a push
// payment already made on chain once it is created.
type zoneClientMethod struct{ testClientMethod }

func (m *zoneClientMethod) CreateCredential(_ context.Context, challenge *mpp.Challenge) (*mpp.Credential, error) {
	m.mu.Lock()
	m.created = append(m.created, challenge.ID)
	m.mu.Unlock()
	return challenge.NewCredential(map[string]any{"type": "zone", "hash": "0x01", "senderTag": "0x02", "zoneId": 3}), nil
}

// A peer that answers a submitted zone credential with a fresh Challenge or
// an invalid-payload rejection gets its answer back, never a second
// withdrawal: the zone credential's payment is already on chain.
func TestPushCredentialIsNotFollowedByAnotherPayment(t *testing.T) {
	for name, answer := range map[string]func(t *testing.T, calls int) error{
		"fresh challenge": func(t *testing.T, calls int) error {
			challenge := mpptest.NewChallenge(secretKey, realm, "test", "charge", map[string]any{"amount": "1", "currency": fmt.Sprint("A", calls)}, mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)))
			data, err := json.Marshal(mpp.MCPPaymentRequiredData{HTTPStatus: 402, Challenges: []*mpp.Challenge{challenge}})
			require.NoError(t, err)
			return &jsonrpc.Error{Code: mpp.MCPPaymentRequiredCode, Message: "Payment Required", Data: data}
		},
		"invalid payload": func(t *testing.T, calls int) error {
			challenge := mpptest.NewChallenge(secretKey, realm, "test", "charge", map[string]any{"amount": "1", "currency": "A"}, mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)))
			data, err := json.Marshal(mpp.MCPPaymentRequiredData{
				HTTPStatus: 402,
				Challenges: []*mpp.Challenge{challenge},
				Problem:    map[string]any{"type": string(mpp.ErrorTypeInvalidPayload)},
			})
			require.NoError(t, err)
			if calls == 1 {
				return &jsonrpc.Error{Code: mpp.MCPPaymentRequiredCode, Message: "Payment Required", Data: data}
			}
			return &jsonrpc.Error{Code: mpp.MCPInvalidParamsCode, Message: "Invalid payload", Data: data}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			calls := 0
			srv := newServer(func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				mu.Lock()
				calls++
				n := calls
				mu.Unlock()
				return nil, answer(t, n)
			})
			payer := &zoneClientMethod{}
			session := connect(t, srv, mcpclient.Wrap(newClient(), mcpclient.Config{Methods: []client.Method{payer}}))
			result, err := callPremium(context.Background(), session, nil)
			require.Nil(t, result)
			var wireErr *jsonrpc.Error
			require.ErrorAs(t, err, &wireErr)
			require.ErrorIs(t, err, mcpclient.ErrPaymentReconciliationRequired)
			var reconciliation *mcpclient.ReconciliationError
			require.ErrorAs(t, err, &reconciliation)
			assert.Equal(t, "zone", reconciliation.Credential.Payload["type"])
			assert.Len(t, payer.credentials(), 1, "a zone credential's withdrawal must not be followed by another")
			mu.Lock()
			assert.Equal(t, 2, calls)
			mu.Unlock()
		})
	}
}
