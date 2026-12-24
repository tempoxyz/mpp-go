package jsonrpc_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mcp/jsonrpc"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
)

const (
	realm     = "example.test"
	secretKey = "test-secret-key-test-secret-key-32"
)

type testMethod struct {
	mu       sync.Mutex
	payments []string
}

func (m *testMethod) Name() string { return "test" }

func (m *testMethod) Intents() map[string]server.Intent {
	intent, err := server.NewIntent("charge", server.IntentHooks{
		Broadcast: func(_ context.Context, credential *mpp.Credential, request map[string]any) (*mpp.Receipt, error) {
			currency, _ := request["currency"].(string)
			m.mu.Lock()
			m.payments = append(m.payments, currency)
			m.mu.Unlock()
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

// decodeRequest parses a request from the wire, as a server would.
func decodeRequest(t *testing.T, raw string) *jsonrpc.Request {
	t.Helper()
	var req jsonrpc.Request
	require.NoError(t, json.Unmarshal([]byte(raw), &req))
	return &req
}

// paidRequest builds a tools/call request carrying credential on the wire.
func paidRequest(t *testing.T, id string, credential any) *jsonrpc.Request {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"method":  "tools/call",
		"params": map[string]any{
			"name":  "premium",
			"_meta": map[string]any{mpp.MCPCredentialMetaKey: credential},
		},
	})
	require.NoError(t, err)
	return decodeRequest(t, string(raw))
}

func paymentData(t *testing.T, res *jsonrpc.Result) *mpp.MCPPaymentRequiredData {
	t.Helper()
	require.True(t, res.IsChallenge())
	require.NotNil(t, res.Challenge.Error)
	data, ok := res.Challenge.Error.PaymentRequired()
	require.True(t, ok)
	return data
}

func TestChargePreservesRequestIDAndReceiptMetadata(t *testing.T) {
	method := &testMethod{}
	payment, err := server.New(method, realm, secretKey)
	require.NoError(t, err)
	params := server.ChargeParams{Amount: "1", Currency: "A"}

	offered, err := jsonrpc.Charge(context.Background(), payment, decodeRequest(t, `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"premium"}}`), params)
	require.NoError(t, err)
	assert.Equal(t, "2.0", offered.Challenge.JSONRPC)
	assert.JSONEq(t, "42", string(offered.Challenge.ID))
	assert.EqualValues(t, mpp.MCPPaymentRequiredCode, offered.Challenge.Error.Code)
	data := paymentData(t, offered)
	assert.Equal(t, 402, data.HTTPStatus)
	require.Len(t, data.Challenges, 1)
	assert.Equal(t, string(mpp.ErrorTypePaymentRequired), data.Problem["type"])
	assert.Empty(t, method.recorded())

	credential := data.Challenges[0].NewCredential(map[string]any{"token": "valid"})
	paid, err := jsonrpc.Charge(context.Background(), payment, paidRequest(t, `"call-43"`, credential), params)
	require.NoError(t, err)
	require.False(t, paid.IsChallenge())
	assert.Equal(t, "A", paid.Receipt.Reference)

	response := paid.WithReceipt(&jsonrpc.Response{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`"call-43"`),
		Result:  map[string]any{"content": []any{}, "_meta": map[string]any{"trace": "kept"}},
	})
	encoded, err := json.Marshal(response)
	require.NoError(t, err)
	var wire struct {
		ID     string `json:"id"`
		Result struct {
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(encoded, &wire))
	assert.Equal(t, "call-43", wire.ID)
	assert.JSONEq(t, `"kept"`, string(wire.Result.Meta["trace"]))
	var receipt mpp.MCPReceipt
	require.NoError(t, json.Unmarshal(wire.Result.Meta[mpp.MCPReceiptMetaKey], &receipt))
	assert.Equal(t, credential.Challenge.ID, receipt.ChallengeID)
	assert.Equal(t, "A", receipt.Reference)
	assert.Equal(t, []string{"A"}, method.recorded())

	// Error responses pass through unchanged.
	failure := &jsonrpc.Response{JSONRPC: "2.0", ID: json.RawMessage("43"), Error: &jsonrpc.Error{Code: -32000, Message: "tool failed"}}
	assert.Equal(t, failure, paid.WithReceipt(failure))
}

func TestChargeRejectionsAndMalformedCredentials(t *testing.T) {
	method := &testMethod{}
	payment, err := server.New(method, realm, secretKey)
	require.NoError(t, err)
	params := server.ChargeParams{Amount: "1", Currency: "A"}

	offered, err := jsonrpc.Charge(context.Background(), payment, decodeRequest(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`), params)
	require.NoError(t, err)
	challenge := paymentData(t, offered).Challenges[0]

	declined, err := jsonrpc.Charge(context.Background(), payment, paidRequest(t, "2", challenge.NewCredential(map[string]any{"token": "declined"})), params)
	require.NoError(t, err)
	assert.EqualValues(t, mpp.MCPPaymentVerificationFailedCode, declined.Challenge.Error.Code)
	assert.JSONEq(t, "2", string(declined.Challenge.ID))
	data := paymentData(t, declined)
	assert.Equal(t, string(mpp.ErrorTypeVerificationFailed), data.Problem["type"])

	for _, value := range []any{"invalid", map[string]any{"challenge": map[string]any{}}, nil} {
		malformed, err := jsonrpc.Charge(context.Background(), payment, paidRequest(t, "3", value), params)
		require.NoError(t, err)
		assert.EqualValues(t, mpp.MCPInvalidParamsCode, malformed.Challenge.Error.Code, "value %v", value)
		assert.Equal(t, string(mpp.ErrorTypeMalformedCredential), paymentData(t, malformed).Problem["type"])
	}
	assert.Equal(t, []string{"A"}, method.recorded())
}

func TestMalformedCredentialReportsPaymentFailedOncePerHandler(t *testing.T) {
	var mu sync.Mutex
	failures := map[string][]error{}
	newPayment := func(name string) *server.Mpp {
		payment, err := server.New(&testMethod{}, realm, secretKey, server.WithEvents(server.Events{
			PaymentFailed: func(_ context.Context, credential *mpp.Credential, err error) {
				assert.Nil(t, credential)
				mu.Lock()
				defer mu.Unlock()
				failures[name] = append(failures[name], err)
			},
		}))
		require.NoError(t, err)
		return payment
	}
	alpha, beta := newPayment("alpha"), newPayment("beta")
	params := server.ChargeParams{Amount: "1", Currency: "A"}

	malformed, err := jsonrpc.Charge(context.Background(), alpha, paidRequest(t, "1", "invalid"), params)
	require.NoError(t, err)
	assert.EqualValues(t, mpp.MCPInvalidParamsCode, malformed.Challenge.Error.Code)
	require.Len(t, failures["alpha"], 1)
	assert.ErrorIs(t, failures["alpha"][0], mpp.ErrorTypeMalformedCredential)

	configs := []server.ComposeConfig{
		{Mpp: alpha, Params: params},
		{Mpp: alpha, Params: server.ChargeParams{Amount: "1", Currency: "B"}},
		{Mpp: beta, Params: server.ChargeParams{Amount: "1", Currency: "C"}},
	}
	malformed, err = jsonrpc.Compose(context.Background(), paidRequest(t, "2", "invalid"), configs...)
	require.NoError(t, err)
	assert.EqualValues(t, mpp.MCPInvalidParamsCode, malformed.Challenge.Error.Code)
	mu.Lock()
	defer mu.Unlock()
	assert.Len(t, failures["alpha"], 2, "once per call for the Mpp shared by two offers")
	require.Len(t, failures["beta"], 1)
	assert.ErrorIs(t, failures["beta"][0], mpp.ErrorTypeMalformedCredential)
}

func TestRequestKeepsLargeIntegersExact(t *testing.T) {
	req := decodeRequest(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"n":9007199254740993}}}`)
	encoded, err := json.Marshal(req.Meta())
	require.NoError(t, err)
	assert.JSONEq(t, `{"n":9007199254740993}`, string(encoded))
	assert.Contains(t, string(encoded), "9007199254740993")
}

// Params and the root-level _meta are decoded only when they are objects:
// positional params and a non-object root _meta never fail the decode.
func TestRequestDecodesNonObjectParamsAndRootMetaLeniently(t *testing.T) {
	for name, tc := range map[string]struct {
		raw          string
		wantParams   map[string]any
		wantRootMeta map[string]any
	}{
		"array params":       {raw: `{"jsonrpc":"2.0","id":1,"method":"m","params":[1,"a"],"_meta":{"k":"v"}}`, wantRootMeta: map[string]any{"k": "v"}},
		"string params":      {raw: `{"jsonrpc":"2.0","id":1,"method":"m","params":"x"}`},
		"null params":        {raw: `{"jsonrpc":"2.0","id":1,"method":"m","params":null,"_meta":null}`},
		"string root _meta":  {raw: `{"jsonrpc":"2.0","id":1,"method":"m","params":{"a":1},"_meta":"x"}`, wantParams: map[string]any{"a": json.Number("1")}},
		"numeric root _meta": {raw: `{"jsonrpc":"2.0","id":1,"method":"m","_meta":12}`},
		"array root _meta":   {raw: `{"jsonrpc":"2.0","id":1,"method":"m","_meta":[{"k":"v"}]}`},
		"bool root _meta":    {raw: `{"jsonrpc":"2.0","id":1,"method":"m","_meta":true}`},
	} {
		t.Run(name, func(t *testing.T) {
			req := decodeRequest(t, tc.raw)
			assert.Equal(t, "m", req.Method)
			assert.JSONEq(t, "1", string(req.ID))
			assert.Equal(t, tc.wantParams, req.Params)
			assert.Equal(t, tc.wantRootMeta, req.RootMeta)
			assert.Nil(t, req.Meta())
		})
	}

	var req jsonrpc.Request
	assert.Error(t, json.Unmarshal([]byte(`{"id":1,"method":"m","params":[1,}`), &req), "invalid JSON still fails")
}

// A Credential is still read when the other _meta placement holds positional
// params or a non-object _meta.
func TestCredentialFoundBesideNonObjectParamsOrRootMeta(t *testing.T) {
	method := &testMethod{}
	payment, err := server.New(method, realm, secretKey)
	require.NoError(t, err)
	params := server.ChargeParams{Amount: "1", Currency: "A"}
	configs := []server.ComposeConfig{{Mpp: payment, Params: params}}

	offered, err := jsonrpc.Charge(context.Background(), payment, decodeRequest(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`), params)
	require.NoError(t, err)
	credential := paymentData(t, offered).Challenges[0].NewCredential(map[string]any{"token": "valid"})
	encoded, err := json.Marshal(credential)
	require.NoError(t, err)
	meta := `{"` + mpp.MCPCredentialMetaKey + `":` + string(encoded) + `}`

	cases := map[string]string{
		"array params, root _meta":         `{"jsonrpc":"2.0","id":2,"method":"eth_call","params":[{"to":"0x1"},"latest"],"_meta":` + meta + `}`,
		"string root _meta, params._meta":  `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"premium","_meta":` + meta + `},"_meta":"x"}`,
		"numeric root _meta, params._meta": `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"premium","_meta":` + meta + `},"_meta":7}`,
		"null params, root _meta":          `{"jsonrpc":"2.0","id":5,"method":"eth_blockNumber","params":null,"_meta":` + meta + `}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			req := decodeRequest(t, raw)

			charged, err := jsonrpc.Charge(context.Background(), payment, req, params)
			require.NoError(t, err)
			require.False(t, charged.IsChallenge())
			assert.Equal(t, "A", charged.Receipt.Reference)

			composed, err := jsonrpc.Compose(context.Background(), req, configs...)
			require.NoError(t, err)
			require.False(t, composed.IsChallenge())
		})
	}
	assert.Len(t, method.recorded(), 2*len(cases))
}

func TestComposeSettlesOnlyTheChosenOffer(t *testing.T) {
	method := &testMethod{}
	payment, err := server.New(method, realm, secretKey)
	require.NoError(t, err)
	configs := []server.ComposeConfig{
		{Mpp: payment, Params: server.ChargeParams{Amount: "1", Currency: "A"}},
		{Mpp: payment, Params: server.ChargeParams{Amount: "1", Currency: "B"}},
	}

	offered, err := jsonrpc.Compose(context.Background(), decodeRequest(t, `{"jsonrpc":"2.0","id":42,"method":"tools/call"}`), configs...)
	require.NoError(t, err)
	data := paymentData(t, offered)
	require.Len(t, data.Challenges, 2)

	credential := data.Challenges[1].NewCredential(map[string]any{"token": "valid"})
	paid, err := jsonrpc.Compose(context.Background(), paidRequest(t, "43", credential), configs...)
	require.NoError(t, err)
	require.False(t, paid.IsChallenge())
	assert.Equal(t, "B", paid.Receipt.Reference)
	assert.Equal(t, []string{"B"}, method.recorded())

	// Like mppx, a malformed Credential is answered with the first offer only.
	malformed, err := jsonrpc.Compose(context.Background(), paidRequest(t, "44", "invalid"), configs...)
	require.NoError(t, err)
	assert.EqualValues(t, mpp.MCPInvalidParamsCode, malformed.Challenge.Error.Code)
	offers := paymentData(t, malformed).Challenges
	require.Len(t, offers, 1)
	assert.Equal(t, "A", offers[0].Request["currency"])
}

// rootMetaRequest builds a generic JSON-RPC request carrying credential in its
// root-level _meta, with no params.
func rootMetaRequest(t *testing.T, id string, credential any) *jsonrpc.Request {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"method":  "eth_getBlockByNumber",
		"_meta":   map[string]any{mpp.MCPCredentialMetaKey: credential},
	})
	require.NoError(t, err)
	return decodeRequest(t, string(raw))
}

func TestChargeAcceptsCredentialInRootLevelMeta(t *testing.T) {
	method := &testMethod{}
	payment, err := server.New(method, realm, secretKey)
	require.NoError(t, err)
	params := server.ChargeParams{Amount: "1", Currency: "A"}

	offered, err := jsonrpc.Charge(context.Background(), payment, decodeRequest(t, `{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber"}`), params)
	require.NoError(t, err)
	credential := paymentData(t, offered).Challenges[0].NewCredential(map[string]any{"token": "valid"})

	paid, err := jsonrpc.Charge(context.Background(), payment, rootMetaRequest(t, "2", credential), params)
	require.NoError(t, err)
	require.False(t, paid.IsChallenge(), "a root-level Credential is read")
	assert.Equal(t, "A", paid.Receipt.Reference)
	assert.Equal(t, []string{"A"}, method.recorded())

	malformed, err := jsonrpc.Charge(context.Background(), payment, rootMetaRequest(t, "3", map[string]any{"challenge": map[string]any{}, "payload": map[string]any{}}), params)
	require.NoError(t, err)
	assert.EqualValues(t, mpp.MCPInvalidParamsCode, malformed.Challenge.Error.Code)
	assert.Equal(t, string(mpp.ErrorTypeMalformedCredential), paymentData(t, malformed).Problem["type"])
	assert.Equal(t, []string{"A"}, method.recorded())
}

func TestComposeAcceptsCredentialInRootLevelMeta(t *testing.T) {
	method := &testMethod{}
	payment, err := server.New(method, realm, secretKey)
	require.NoError(t, err)
	config := server.ComposeConfig{Mpp: payment, Params: server.ChargeParams{Amount: "1", Currency: "A"}}

	offered, err := jsonrpc.Compose(context.Background(), decodeRequest(t, `{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber"}`), config)
	require.NoError(t, err)
	credential := paymentData(t, offered).Challenges[0].NewCredential(map[string]any{"token": "valid"})

	paid, err := jsonrpc.Compose(context.Background(), rootMetaRequest(t, "2", credential), config)
	require.NoError(t, err)
	require.False(t, paid.IsChallenge(), "a root-level Credential is read")
	assert.Equal(t, []string{"A"}, method.recorded())
}

func TestNotificationCredentialIsIgnored(t *testing.T) {
	method := &testMethod{}
	var failures int
	payment, err := server.New(method, realm, secretKey, server.WithEvents(server.Events{
		PaymentFailed: func(context.Context, *mpp.Credential, error) { failures++ },
	}))
	require.NoError(t, err)
	params := server.ChargeParams{Amount: "1", Currency: "A"}
	configs := []server.ComposeConfig{{Mpp: payment, Params: params}}

	offered, err := jsonrpc.Charge(context.Background(), payment, decodeRequest(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`), params)
	require.NoError(t, err)
	credential := paymentData(t, offered).Challenges[0].NewCredential(map[string]any{"token": "valid"})
	encoded, err := json.Marshal(credential)
	require.NoError(t, err)

	for name, raw := range map[string]string{
		"params._meta": `{"jsonrpc":"2.0","method":"tools/call","params":{"_meta":{"` + mpp.MCPCredentialMetaKey + `":` + string(encoded) + `}}}`,
		"root _meta":   `{"jsonrpc":"2.0","method":"tools/call","_meta":{"` + mpp.MCPCredentialMetaKey + `":` + string(encoded) + `}}`,
	} {
		notification := decodeRequest(t, raw)
		require.Empty(t, notification.ID)

		charged, err := jsonrpc.Charge(context.Background(), payment, notification, params)
		require.NoError(t, err)
		require.True(t, charged.IsChallenge(), name)
		assert.Equal(t, string(mpp.ErrorTypePaymentRequired), paymentData(t, charged).Problem["type"], name)

		composed, err := jsonrpc.Compose(context.Background(), notification, configs...)
		require.NoError(t, err)
		require.True(t, composed.IsChallenge(), name)
		assert.Equal(t, string(mpp.ErrorTypePaymentRequired), paymentData(t, composed).Problem["type"], name)
	}
	assert.Empty(t, method.recorded(), "a notification's Credential is never verified")
	assert.Zero(t, failures)

	// An id of null is still a request.
	paid, err := jsonrpc.Charge(context.Background(), payment, paidRequest(t, "null", credential), params)
	require.NoError(t, err)
	require.False(t, paid.IsChallenge())
	assert.Equal(t, []string{"A"}, method.recorded())
}

// A Request built in Go is never a notification: one without an ID is still
// paid, from params._meta or the root-level _meta, as before notifications
// were recognized.
func TestGoBuiltRequestWithoutIDIsPaid(t *testing.T) {
	method := &testMethod{}
	payment, err := server.New(method, realm, secretKey)
	require.NoError(t, err)
	params := server.ChargeParams{Amount: "1", Currency: "A"}
	configs := []server.ComposeConfig{{Mpp: payment, Params: params}}

	offered, err := jsonrpc.Charge(context.Background(), payment, &jsonrpc.Request{Method: "tools/call"}, params)
	require.NoError(t, err)
	credential := paymentData(t, offered).Challenges[0].NewCredential(map[string]any{"token": "valid"})
	meta := map[string]any{mpp.MCPCredentialMetaKey: credential}

	for name, req := range map[string]*jsonrpc.Request{
		"params._meta": {Method: "tools/call", Params: map[string]any{"name": "premium", "_meta": meta}},
		"root _meta":   {Method: "tools/call", RootMeta: meta},
	} {
		charged, err := jsonrpc.Charge(context.Background(), payment, req, params)
		require.NoError(t, err)
		require.False(t, charged.IsChallenge(), name)
		assert.Equal(t, "A", charged.Receipt.Reference, name)

		composed, err := jsonrpc.Compose(context.Background(), req, configs...)
		require.NoError(t, err)
		require.False(t, composed.IsChallenge(), name)
	}
	assert.Equal(t, []string{"A", "A", "A", "A"}, method.recorded())
}
