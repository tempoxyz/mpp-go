package chargeserver

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// testAmount parses an atomic amount, panicking on a typo in a test.
func testAmount(value string) mpp.Amount {
	amount, err := mpp.ParseAtomic(value)
	if err != nil {
		panic(err)
	}
	return amount
}

// testAddress parses a hex address, panicking on a typo in a test.
func testAddress(value string) tempo.Address {
	address, err := tempo.ParseAddress(value)
	if err != nil {
		panic(err)
	}
	return address
}

func TestDecodeCallTransferRejectsPaddedCalldata(t *testing.T) {
	t.Parallel()

	amount := big.NewInt(1000000)
	transferData := common.FromHex(tempo.EncodeTransfer(testRecipient, amount))
	if _, ok := decodeCallTransfer(transferData); !assert.True(t, ok,
		"decodeCallTransfer() = false, want true for exact transfer calldata") {
		return
	}
	if _, ok := decodeCallTransfer(append(append([]byte(nil), transferData...), 0x01)); !assert.False(t, ok,
		"decodeCallTransfer() = true, want false for padded transfer calldata") {
		return
	}

	memo := "0x" + strings.Repeat("ab", 32)
	transferWithMemo, err := tempo.EncodeTransferWithMemo(testRecipient, amount, memo)
	if !assert.NoError(t, err,
		"EncodeTransferWithMemo() returned an unexpected error") {
		return
	}
	transferWithMemoData := common.FromHex(transferWithMemo)
	if _, ok := decodeCallTransfer(transferWithMemoData); !assert.True(t, ok,
		"decodeCallTransfer() = false, want true for exact transferWithMemo calldata") {
		return
	}
	if _, ok := decodeCallTransfer(append(append([]byte(nil), transferWithMemoData...), 0x01)); !assert.False(t, ok,
		"decodeCallTransfer() = true, want false for padded transferWithMemo calldata") {
		return
	}
}

func TestChargeFlow_HashCredentialRejectsExtraTransferLogs(t *testing.T) {
	ctx := context.Background()
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:         "0.50",
		Currency:       testCurrency,
		Recipient:      testRecipient,
		Decimals:       6,
		ChainID:        42431,
		SupportedModes: []tempo.ChargeMode{tempo.ChargeModePush},
		Splits: []tempo.SplitParams{{
			Amount:    "0.10",
			Recipient: "0x3c44cdddb6a900fa2b585dd299e03d12fa4293bc",
		}},
	})
	if !assert.NoErrorf(t, err,
		"NormalizeChargeRequest() error = %v", err) {
		return
	}

	rpc := newMockRPC(request)
	rpc.onSend = func(raw string) (string, map[string]any, error) {
		tx, err := deserializeTestTx(raw)
		if err != nil {
			return "", nil, err
		}
		sender, err := tempotx.VerifySignature(tx)
		if err != nil {
			return "", nil, err
		}
		receipt := buildReceipt(raw, request, sender)
		logs := append([]any(nil), receipt["logs"].([]any)...)
		logs = append(logs, transferLog(request.Currency, sender.Hex(), request.Recipient, big.NewInt(1), ""))
		receipt["logs"] = logs
		return mustTxHash(raw), receipt, nil
	}
	clientMethod := newClientMethod(t, rpc, tempo.CredentialTypeHash)
	challenge := buildChallenge(t, request)

	credential, err := clientMethod.CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}

	if _, err := intent.Verify(ctx, credential, request.Map()); err == nil || !strings.Contains(err.Error(), "does not satisfy") {
		assert.Failf(t, "", "Verify() error = %v, want receipt mismatch", err)
		return
	}
}

func TestChargeFlow_HashCredentialIgnoresFeeControllerLogs(t *testing.T) {
	ctx := context.Background()
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:         "0.50",
		Currency:       testCurrency,
		Recipient:      testRecipient,
		Decimals:       6,
		ChainID:        42431,
		SupportedModes: []tempo.ChargeMode{tempo.ChargeModePush},
	})
	if !assert.NoErrorf(t, err,
		"NormalizeChargeRequest() error = %v", err) {
		return
	}

	rpc := newMockRPC(request)
	rpc.onSend = func(raw string) (string, map[string]any, error) {
		tx, err := deserializeTestTx(raw)
		if err != nil {
			return "", nil, err
		}
		sender, err := tempotx.VerifySignature(tx)
		if err != nil {
			return "", nil, err
		}
		receipt := buildReceipt(raw, request, sender)
		logs := append([]any(nil), receipt["logs"].([]any)...)
		logs = append(logs, transferLog(request.Currency, sender.Hex(), "0xfeec000000000000000000000000000000000000", big.NewInt(1), ""))
		receipt["logs"] = logs
		return mustTxHash(raw), receipt, nil
	}
	clientMethod := newClientMethod(t, rpc, tempo.CredentialTypeHash)
	challenge := buildChallenge(t, request)

	credential, err := clientMethod.CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}

	if _, err := intent.Verify(ctx, credential, request.Map()); err != nil {
		assert.Failf(t, "", "Verify() error = %v", err)
		return
	}
}

func TestMatchTransfers_RejectsConflictingSplitAttributionMemos(t *testing.T) {
	t.Parallel()

	const (
		challengeID    = "challenge-1"
		splitRecipient = "0x3c44cdddb6a900fa2b585dd299e03d12fa4293bc"
	)
	bound := tempo.EncodeAttribution(testRealm, "", challengeID)
	memos := map[string]string{
		"bound":           bound,
		"other challenge": tempo.EncodeAttribution(testRealm, "", "other-challenge"),
		"other realm":     tempo.EncodeAttribution("other.example.com", "", challengeID),
		"other client":    tempo.EncodeAttribution(testRealm, "another-client", challengeID),
		"uppercase":       "0x" + strings.ToUpper(strings.TrimPrefix(bound, "0x")),
		"custom":          "0x" + strings.Repeat("ab", 32),
		"plain":           "",
	}
	expected := expectedTransfers(tempo.ChargeRequest{
		Amount:    "1000000",
		Recipient: testRecipient,
		MethodDetails: tempo.MethodDetails{
			Splits: []tempo.Split{{Amount: "200000", Recipient: splitRecipient}},
		},
	})

	tests := []struct {
		primary, split string
		accepted       bool
	}{
		{"bound", "plain", true},
		{"bound", "bound", true},
		{"bound", "other client", true},
		{"bound", "uppercase", true},
		{"bound", "custom", true},
		{"bound", "other challenge", false},
		{"other challenge", "bound", false},
		// Another realm's attribution memo is rejected too: that realm
		// could accept the same transfer as a push credential.
		{"bound", "other realm", false},
		{"other realm", "bound", false},
		{"other challenge", "plain", false},
		{"other realm", "plain", false},
		// The primary's attribution memo is optional.
		{"plain", "plain", true},
		{"custom", "plain", true},
		{"custom", "custom", true},
		{"plain", "other challenge", false},
	}
	for _, tt := range tests {
		t.Run(tt.primary+"/"+tt.split, func(t *testing.T) {
			t.Parallel()
			transfer := func(amount, recipient, memo string) decodedTransfer {
				return decodedTransfer{amount: testAmount(amount), recipient: testAddress(recipient), hasMemo: memo != "", memo: memo}
			}
			actual := []decodedTransfer{
				transfer("800000", testRecipient, memos[tt.primary]),
				transfer("200000", splitRecipient, memos[tt.split]),
			}
			assert.Equal(t, tt.accepted, matchTransfers(actual, expected, testRealm, challengeID))
		})
	}
}

func TestMatchTransfers_AcceptsConfiguredAttributionShapedSplitMemo(t *testing.T) {
	t.Parallel()

	const (
		challengeID    = "challenge-1"
		splitRecipient = "0x3c44cdddb6a900fa2b585dd299e03d12fa4293bc"
	)
	// A server-configured split memo is static, so it can never carry this
	// challenge's nonce even when it has the attribution layout.
	configured := tempo.EncodeAttribution("partner.example.com", "", "partner-challenge")
	expected := expectedTransfers(tempo.ChargeRequest{
		Amount:    "1000000",
		Recipient: testRecipient,
		MethodDetails: tempo.MethodDetails{
			Splits: []tempo.Split{{Amount: "200000", Recipient: splitRecipient, Memo: configured}},
		},
	})
	actual := []decodedTransfer{
		{amount: testAmount("800000"), recipient: testAddress(testRecipient), hasMemo: true, memo: tempo.EncodeAttribution(testRealm, "", challengeID)},
		{amount: testAmount("200000"), recipient: testAddress(splitRecipient), hasMemo: true, memo: configured},
	}
	assert.True(t, matchTransfers(actual, expected, testRealm, challengeID))

	actual[1].memo = tempo.EncodeAttribution("partner.example.com", "", "other-challenge")
	assert.False(t, matchTransfers(actual, expected, testRealm, challengeID))
}

func TestChargeFlow_HashCredentialRejectsReplayWithAlternateSpelling(t *testing.T) {
	ctx := context.Background()
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount:         "0.50",
		Currency:       testCurrency,
		Recipient:      testRecipient,
		Decimals:       6,
		ChainID:        42431,
		SupportedModes: []tempo.ChargeMode{tempo.ChargeModePush},
	})
	if !assert.NoErrorf(t, err,
		"NormalizeChargeRequest() error = %v", err) {
		return
	}

	rpc := newMockRPC(request)
	// Nodes look receipts up by value, so every spelling of the hash resolves
	// to the same receipt; the replay key must not depend on the spelling.
	rpc.onGetReceipt = func(hash string) (*temporpc.JSONRPCResponse, error) {
		normalized := strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(hash, "0x"), "0X"))
		return &temporpc.JSONRPCResponse{Result: rpc.receipts["0x"+normalized]}, nil
	}
	challenge := buildChallenge(t, request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeHash).CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}
	if _, err := intent.Verify(ctx, credential, request.Map()); err != nil {
		assert.Failf(t, "", "Verify() error = %v", err)
		return
	}

	paidHash := credential.Payload["hash"].(string)
	for name, spelling := range map[string]string{
		"unprefixed": strings.TrimPrefix(paidHash, "0x"),
		"uppercase":  "0X" + strings.ToUpper(strings.TrimPrefix(paidHash, "0x")),
	} {
		replay := *credential
		replay.Payload = map[string]any{"type": "hash", "hash": spelling}
		_, err := intent.Verify(ctx, &replay, request.Map())
		assert.ErrorContainsf(t, err, "already used", "%s replay should be rejected", name)
	}
}

func TestChargeFlow_HashCredentialAcceptsAttributionMemo(t *testing.T) {
	ctx := context.Background()
	method := newMethod(methodConfig{Intent: testStoredIntent(),
		Currencies: []string{testCurrency},
		Recipient:  testRecipient,
		Decimals:   6,
		ChainID:    42431,
	})
	requestMap, err := method.BuildChargeRequest(server.ChargeParams{
		Amount:         "0.50",
		SupportedModes: []tempo.ChargeMode{tempo.ChargeModePush},
	})
	if !assert.NoErrorf(t, err,
		"BuildChargeRequest() error = %v", err) {
		return
	}
	request, err := tempo.ParseChargeRequest(requestMap)
	if !assert.NoErrorf(t, err,
		"ParseChargeRequest() error = %v", err) {
		return
	}
	if !assert.Equal(t, []tempo.ChargeMode{tempo.ChargeModePush}, request.MethodDetails.SupportedModes) {
		return
	}

	rpc := newMockRPC(request)
	challenge := buildChallenge(t, request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeHash).CreateCredential(ctx, challenge)
	if !assert.NoErrorf(t, err,
		"CreateCredential() error = %v", err) {
		return
	}

	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	if !assert.NoErrorf(t, err,
		"NewIntent() error = %v", err) {
		return
	}

	receipt, err := intent.Verify(ctx, credential, request.Map())
	if !assert.NoErrorf(t, err, "Verify() error = %v", err) ||
		!assert.Equal(t, credential.Payload["hash"], receipt.Reference) {
		return
	}

	if _, err := intent.Verify(ctx, credential, request.Map()); err == nil || !strings.Contains(err.Error(), "already used") {
		assert.Failf(t, "", "Verify() error = %v, want hash replay rejection", err)
		return
	}
}

func TestCanonicalReceiptTransfers_PairsDuplicateMemoTransfersWithDistinctBaseLogs(t *testing.T) {
	t.Parallel()

	transfers := []decodedTransfer{
		{amount: testAmount("500000"), recipient: testAddress(testRecipient)},
		{amount: testAmount("500000"), hasMemo: true, memo: "0x01", recipient: testAddress(testRecipient)},
		{amount: testAmount("500000"), recipient: testAddress(testRecipient)},
		{amount: testAmount("500000"), hasMemo: true, memo: "0x02", recipient: testAddress(testRecipient)},
	}

	got, ok := canonicalReceiptTransfers(transfers)
	want := []decodedTransfer{
		{amount: testAmount("500000"), hasMemo: true, memo: "0x01", recipient: testAddress(testRecipient)},
		{amount: testAmount("500000"), hasMemo: true, memo: "0x02", recipient: testAddress(testRecipient)},
	}

	assert.True(t, ok)
	assert.Equal(t, want, got)
}

func TestCanonicalReceiptTransfers_RejectsUnpairedMemoTransfers(t *testing.T) {
	t.Parallel()

	transfers := []decodedTransfer{
		{amount: testAmount("500000"), recipient: testAddress(testRecipient)},
		{amount: testAmount("500000"), hasMemo: true, memo: "0x01", recipient: testAddress(testRecipient)},
		{amount: testAmount("500000"), recipient: testAddress(testRecipient)},
		{amount: testAmount("500000"), hasMemo: true, memo: "0x02", recipient: testAddress(testRecipient)},
		{amount: testAmount("500000"), hasMemo: true, memo: "0x03", recipient: testAddress(testRecipient)},
	}

	got, ok := canonicalReceiptTransfers(transfers)

	assert.False(t, ok)
	assert.Nil(t, got)
}

func TestChargeFlow_HashReceiptReportsFundingCurrency(t *testing.T) {
	for _, scenario := range []string{"direct", "single", "unrelated", "missing", "sender"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			request := buildRequest(t, false, nil)
			rpc := newMockRPC(request)
			credential, err := newClientMethod(t, rpc, tempo.CredentialTypeHash).CreateCredential(ctx, buildChallenge(t, request))
			if !assert.NoError(t, err) || !assert.Len(t, rpc.sentRawTxs, 1) {
				return
			}
			tx, err := deserializeTestTx(rpc.sentRawTxs[0])
			if !assert.NoError(t, err) {
				return
			}
			sender, err := tempotx.VerifySignature(tx)
			if !assert.NoError(t, err) {
				return
			}
			calls := make([]any, 0, len(tx.Calls)+1)
			for _, call := range tx.Calls {
				calls = append(calls, map[string]any{"to": call.To.Hex(), "data": hexutil.Encode(call.Data), "value": "0x0"})
			}
			transaction := map[string]any{"hash": testReceiptHash, "from": sender.Hex(), "type": "0x76", "calls": calls}
			switch scenario {
			case "single":
				if !assert.Len(t, calls, 1) {
					return
				}
				call := calls[0].(map[string]any)
				transaction = map[string]any{"hash": testReceiptHash, "from": sender.Hex(), "type": "0x2", "to": call["to"], "input": call["data"]}
			case "unrelated":
				transaction["calls"] = append(calls, map[string]any{
					"to":   tempo.PathUSDAddress,
					"data": hexutil.Encode(common.FromHex(tempo.TransferSelector + strings.Repeat("0", 64) + fmt.Sprintf("%064x", 1))),
				})
			case "sender":
				transaction["from"] = common.HexToAddress("0x3333333333333333333333333333333333333333").Hex()
			}
			rpc.onGetTransaction = func(hash string) (*temporpc.JSONRPCResponse, error) {
				if scenario == "missing" {
					return &temporpc.JSONRPCResponse{}, nil
				}
				return &temporpc.JSONRPCResponse{Result: transaction}, nil
			}
			intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
			if !assert.NoError(t, err) {
				return
			}

			receipt, err := intent.Verify(ctx, credential, request.Map())
			if !assert.NoError(t, err) {
				return
			}
			want := ""
			if scenario == "direct" || scenario == "single" {
				want = request.Currency
			}
			assert.Equal(t, want, receipt.FundingCurrency)
		})
	}
}

func TestChargeFlow_TransactionReceiptReportsFundingCurrency(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeTransaction).CreateCredential(ctx, buildChallenge(t, request))
	if !assert.NoError(t, err) {
		return
	}
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	if !assert.NoError(t, err) {
		return
	}

	receipt, err := intent.Verify(ctx, credential, request.Map())
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, request.Currency, receipt.FundingCurrency)
}

func TestChargeFlow_HashFundingLookupRunsBeforeReplayCommit(t *testing.T) {
	ctx := context.Background()
	request := buildRequest(t, false, nil)
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeHash).CreateCredential(ctx, buildChallenge(t, request))
	if !assert.NoError(t, err) {
		return
	}
	store := tempo.NewMemoryStore()
	lookups := 0
	rpc.onGetTransaction = func(hash string) (*temporpc.JSONRPCResponse, error) {
		lookups++
		_, used, err := store.Get(ctx, tempo.ChargeStoreKey(hash))
		assert.NoError(t, err)
		assert.False(t, used, "transaction hash was consumed before the funding-currency lookup")
		return &temporpc.JSONRPCResponse{}, nil
	}
	intent, err := NewIntent(IntentConfig{Store: store, RPC: rpc})
	if !assert.NoError(t, err) {
		return
	}

	_, err = intent.Verify(ctx, credential, request.Map())
	assert.NoError(t, err)
	assert.Equal(t, 1, lookups)
}

// A hash credential's source must name the chain the challenge is bound to,
// as for transaction credentials and in mppx, also when the challenge omits
// chainId and is bound to the chain the RPC serves.
func TestChargeFlow_HashCredentialRejectsSourceOnAnotherChain(t *testing.T) {
	ctx := context.Background()
	request, err := tempo.NormalizeChargeRequest(tempo.ChargeRequestParams{
		Amount: "0.50", Currency: testCurrency, Recipient: testRecipient, Decimals: 6,
	})
	require.NoError(t, err)
	require.Nil(t, request.MethodDetails.ChainID)
	rpc := newMockRPC(request)
	credential, err := newClientMethod(t, rpc, tempo.CredentialTypeHash).CreateCredential(ctx, buildChallenge(t, request))
	require.NoError(t, err)
	credential.Source = strings.Replace(credential.Source, ":42431:", ":4217:", 1)
	require.Contains(t, credential.Source, ":4217:")
	intent, err := NewIntent(IntentConfig{Store: tempo.NewMemoryStore(), RPC: rpc})
	require.NoError(t, err)

	_, err = intent.Verify(ctx, credential, request.Map())
	require.ErrorContains(t, err, "source chain id does not match")
}
