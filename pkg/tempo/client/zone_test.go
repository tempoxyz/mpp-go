package chargeclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"
	temposigner "github.com/tempoxyz/tempo-go/pkg/signer"
	tempotx "github.com/tempoxyz/tempo-go/pkg/transaction"

	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/internal/paymentctx"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/zone"
)

const (
	zoneTestChainID    = int64(1_424_310_003)
	zoneTestSettlement = "0xabababababababababababababababababababababababababababababababab"
	zoneTestFee        = 1_000
)

// zoneTestRPC is a Zone RPC. In "fail" mode every call fails with
// "zone used", to show whether the method used the Zone; "ok" withdraws;
// "prepare" fails before sending; "send" loses the send response and never
// shows a receipt; "reject" has the Zone reject the send with a JSON-RPC
// error; "internal" has it answer the send with an unrecognized JSON-RPC
// error and never show the transaction; "nonce" and "imported" have it
// answer a send it took with a JSON-RPC error; "pending" has it refuse a
// send for insufficient funds while the transaction is pending, showing its
// receipt only on a later poll, and "stuck" likewise but never shows a
// receipt; "revert" reverts the withdrawal. When sending is set, a send
// signals it and then waits for release; when looking is set, a receipt
// lookup does the same.
type zoneTestRPC struct {
	mode     string
	sending  chan struct{}
	release  chan struct{}
	looking  chan struct{}
	mu       sync.Mutex
	calls    []string
	sent     []string
	receipts int
	// status, when set, replaces the status of a successful withdrawal's
	// receipt; noStatus leaves it out.
	status   any
	noStatus bool
	// event, when set, spoils the WithdrawalRequested event of a successful
	// withdrawal's receipt: "none" leaves it out, as a Zone RPC that redacts
	// other contracts' logs does, "garbled" makes its data
	// undecodable, and "sender", "token", "to", "amount" or "memo" changes
	// that field; "hash" gives the receipt another transaction hash.
	event string
	// answerHash, when set, is the hash a successful send answers with.
	answerHash string
	// lastFallbackNonce is the outbox's lastFallbackNonce after block 0xa,
	// which holds every withdrawal: 1 unless set. It is 0 before.
	lastFallbackNonce uint64
	// failNonceReads fails every lastFallbackNonce read; hangNonceReads
	// holds each until its context ends.
	failNonceReads bool
	hangNonceReads bool
	// onNonce, when set, runs at the nonce lookup.
	onNonce   func()
	onReceipt func()
	onSend    func()
	// trackNonce has the Zone answer the nonce lookup with the number of
	// transactions sent, as a pending nonce, and refuse a send whose nonce
	// was already sent with "nonce too low".
	trackNonce bool
	nonces     map[uint64]bool
}

func (r *zoneTestRPC) record(method string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, method)
}

func (r *zoneTestRPC) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *zoneTestRPC) GetChainID(context.Context) (uint64, error) {
	r.record("eth_chainId")
	return uint64(zoneTestChainID), nil
}

func (r *zoneTestRPC) GetTransactionCount(context.Context, string) (uint64, error) {
	r.record("eth_getTransactionCount")
	if r.onNonce != nil {
		r.onNonce()
	}
	if r.mode == "fail" {
		return 0, errors.New("zone used")
	}
	if r.trackNonce {
		r.mu.Lock()
		defer r.mu.Unlock()
		return uint64(len(r.nonces)), nil
	}
	return 0, nil
}

func (r *zoneTestRPC) SendRawTransaction(_ context.Context, serialized string) (string, error) {
	r.record("eth_sendRawTransaction")
	if r.trackNonce {
		tx, err := tempotx.Deserialize(serialized)
		if err != nil {
			return "", err
		}
		r.mu.Lock()
		used := r.nonces[tx.Nonce]
		if !used {
			if r.nonces == nil {
				r.nonces = map[uint64]bool{}
			}
			r.nonces[tx.Nonce] = true
		}
		r.mu.Unlock()
		if used {
			return "", fmt.Errorf("eth_sendRawTransaction: %w", &temporpc.JSONRPCError{Code: -32003, Message: "nonce too low"})
		}
	}
	r.mu.Lock()
	r.sent = append(r.sent, serialized)
	r.mu.Unlock()
	if r.onSend != nil {
		r.onSend()
	}
	if r.sending != nil {
		r.sending <- struct{}{}
		<-r.release
	}
	switch r.mode {
	case "fail", "send":
		return "", errors.New("connection lost")
	case "reject":
		return "", fmt.Errorf("eth_sendRawTransaction: %w", &temporpc.JSONRPCError{Code: -32000, Message: "insufficient funds for gas"})
	case "internal":
		return "", fmt.Errorf("eth_sendRawTransaction: %w", &temporpc.JSONRPCError{Code: -32000, Message: "internal error"})
	case "nonce":
		return "", fmt.Errorf("eth_sendRawTransaction: %w", &temporpc.JSONRPCError{Code: -32003, Message: "nonce too low"})
	case "imported":
		return "", fmt.Errorf("eth_sendRawTransaction: %w", &temporpc.JSONRPCError{Code: -32000, Message: "transaction already imported"})
	case "pending", "stuck":
		return "", fmt.Errorf("eth_sendRawTransaction: %w", &temporpc.JSONRPCError{Code: -32000, Message: "insufficient funds for gas"})
	}
	if r.answerHash != "" {
		return r.answerHash, nil
	}
	return crypto.Keccak256Hash(common.FromHex(serialized)).Hex(), nil
}

func (r *zoneTestRPC) SendRequest(ctx context.Context, method string, params ...interface{}) (*temporpc.JSONRPCResponse, error) {
	r.record(method)
	if r.mode == "fail" {
		time.Sleep(10 * time.Millisecond)
		return nil, errors.New("zone used")
	}
	switch method {
	case "eth_call":
		if r.mode == "prepare" {
			return nil, errors.New("connection lost")
		}
		call := params[0].(map[string]any)
		if call["data"] == hexutil.Encode(zone.OutboxABI.Methods["lastFallbackNonce"].ID) {
			r.mu.Lock()
			if r.hangNonceReads {
				r.mu.Unlock()
				<-ctx.Done()
				return nil, ctx.Err()
			}
			defer r.mu.Unlock()
			if r.failNonceReads {
				return nil, errors.New("read failed")
			}
			nonce := uint64(0)
			if params[1] == "0xa" {
				nonce = max(r.lastFallbackNonce, 1)
			}
			return &temporpc.JSONRPCResponse{Result: fmt.Sprintf("0x%064x", nonce)}, nil
		}
		return &temporpc.JSONRPCResponse{Result: fmt.Sprintf("0x%064x", zoneTestFee)}, nil
	case "eth_gasPrice":
		return &temporpc.JSONRPCResponse{Result: "0x1"}, nil
	case "eth_getTransactionReceipt":
		if r.onReceipt != nil {
			r.onReceipt()
		}
		r.mu.Lock()
		r.receipts++
		receipts := r.receipts
		looking := r.looking
		r.mu.Unlock()
		if looking != nil {
			looking <- struct{}{}
			<-r.release
		}
		if r.mode == "send" || r.mode == "reject" || r.mode == "internal" || r.mode == "stuck" || (r.mode == "pending" && receipts == 1) {
			return &temporpc.JSONRPCResponse{Result: nil}, nil
		}
		return &temporpc.JSONRPCResponse{Result: r.receipt(params[0].(string))}, nil
	case "eth_getTransactionByHash":
		if r.mode == "pending" || r.mode == "stuck" {
			return &temporpc.JSONRPCResponse{Result: map[string]any{"hash": params[0]}}, nil
		}
		return &temporpc.JSONRPCResponse{Result: nil}, nil
	}
	return nil, fmt.Errorf("zone: unexpected %s", method)
}

// receipt returns the receipt of the withdrawal sent as hash, or else of the
// last withdrawal sent.
func (r *zoneTestRPC) receipt(hash string) map[string]any {
	if r.mode == "revert" {
		return map[string]any{"transactionHash": hash, "status": "0x0", "logs": []any{}}
	}
	r.mu.Lock()
	serialized := r.sent[len(r.sent)-1]
	for _, sent := range r.sent {
		if crypto.Keccak256Hash(common.FromHex(sent)).Hex() == hash {
			serialized = sent
		}
	}
	r.mu.Unlock()
	tx, err := tempotx.Deserialize(serialized)
	if err != nil {
		panic(err)
	}
	sender, err := tempotx.VerifySignature(tx)
	if err != nil {
		panic(err)
	}
	// The event shows the withdrawal the transaction requested.
	values, err := zone.OutboxABI.Methods["requestWithdrawal"].Inputs.Unpack(tx.Calls[1].Data[4:])
	if err != nil {
		panic(err)
	}
	token, to, amount, memo := values[0].(common.Address), values[1].(common.Address), values[2].(*big.Int), values[3].([32]byte)
	r.mu.Lock()
	defer r.mu.Unlock()
	switch r.event {
	case "sender":
		sender = common.HexToAddress("0x00000000000000000000000000000000000000aa")
	case "token":
		token = common.HexToAddress("0x00000000000000000000000000000000000000bb")
	case "to":
		to = common.HexToAddress("0x00000000000000000000000000000000000000cc")
	case "amount":
		amount = new(big.Int).Add(amount, big.NewInt(1))
	case "memo":
		memo[31] ^= 1
	case "hash":
		hash = common.HexToHash("0x01").Hex()
	}
	data, err := zone.OutboxABI.Events["WithdrawalRequested"].Inputs.NonIndexed().Pack(
		token, to, amount, big.NewInt(zoneTestFee), memo, uint64(0), uint64(1), []byte{}, []byte{})
	if err != nil {
		panic(err)
	}
	if r.event == "garbled" {
		data = data[:len(data)-1]
	}
	logs := []any{map[string]any{
		"address": zone.OutboxAddress.Hex(),
		"topics":  []any{zone.RequestedTopic.Hex(), common.BigToHash(big.NewInt(0)).Hex(), common.BytesToHash(sender.Bytes()).Hex()},
		"data":    hexutil.Encode(data),
	}}
	if r.event == "none" {
		logs = []any{}
	}
	receipt := map[string]any{
		"transactionHash": hash,
		"blockNumber":     "0xa",
		"status":          "0x1",
		"logs":            logs,
	}
	if r.status != nil {
		receipt["status"] = r.status
	}
	if r.noStatus {
		delete(receipt, "status")
	}
	return receipt
}

// zoneTestTempoRPC is the Tempo RPC; it shows a settlement once settled, in
// any block range, or when settledAt is set only in ranges that include it.
// Its head is block 0x10 unless head is set.
type zoneTestTempoRPC struct {
	mu      sync.Mutex
	settled bool
	// bounced has the settlement's WithdrawalProcessed event report
	// callbackSuccess false.
	bounced   bool
	settledAt uint64
	head      uint64
	topics    []any
	ranges    [][2]uint64
}

func (r *zoneTestTempoRPC) GetChainID(context.Context) (uint64, error) { return 42431, nil }

func (r *zoneTestTempoRPC) GetTransactionCount(context.Context, string) (uint64, error) {
	return 0, errors.New("tempo: unexpected nonce")
}

func (r *zoneTestTempoRPC) SendRawTransaction(context.Context, string) (string, error) {
	return "", errors.New("tempo: unexpected send")
}

func (r *zoneTestTempoRPC) SendRequest(_ context.Context, method string, params ...interface{}) (*temporpc.JSONRPCResponse, error) {
	switch method {
	case "eth_blockNumber":
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.head != 0 {
			return &temporpc.JSONRPCResponse{Result: hexutil.EncodeUint64(r.head)}, nil
		}
		return &temporpc.JSONRPCResponse{Result: "0x10"}, nil
	case "eth_getLogs":
		r.mu.Lock()
		defer r.mu.Unlock()
		filter := params[0].(map[string]any)
		r.topics = filter["topics"].([]any)
		from := hexutil.MustDecodeUint64(filter["fromBlock"].(string))
		to := hexutil.MustDecodeUint64(filter["toBlock"].(string))
		r.ranges = append(r.ranges, [2]uint64{from, to})
		if !r.settled || (r.settledAt != 0 && (r.settledAt < from || r.settledAt > to)) {
			return &temporpc.JSONRPCResponse{Result: []any{}}, nil
		}
		// The log carries the tag the filter asked for, or the first of several.
		tag := r.topics[2]
		if tags, ok := tag.([]string); ok {
			tag = tags[0]
		}
		entry := map[string]any{"transactionHash": zoneTestSettlement, "topics": []any{r.topics[0], r.topics[1], tag}}
		if r.bounced {
			data, err := zone.PortalABI.Events["WithdrawalProcessed"].Inputs.NonIndexed().Pack(common.HexToAddress(testCurrency), big.NewInt(1_000_000), false)
			if err != nil {
				return nil, err
			}
			entry["data"] = hexutil.Encode(data)
		}
		return &temporpc.JSONRPCResponse{Result: []any{entry}}, nil
	}
	return nil, fmt.Errorf("tempo: %s", method)
}

func allowAll(context.Context, tempo.ChargeRequest) error { return nil }

func newZoneMethod(t *testing.T, zoneRPC *zoneTestRPC, chainID int64, configure func(*Config)) (*Method, *zoneTestTempoRPC) {
	t.Helper()
	tempoRPC := &zoneTestTempoRPC{settled: true}
	config := Config{
		PrivateKey:    testPrivateKey,
		RPC:           tempoRPC,
		PaymentPolicy: allowAll,
		Zone:          &Zone{RPC: zoneRPC, ChainID: chainID},
	}
	if configure != nil {
		configure(&config)
	}
	method, err := New(config)
	require.NoError(t, err)
	method.zoneReceiptTimeout = 50 * time.Millisecond
	return method, tempoRPC
}

func zoneChallenge(t *testing.T, configure func(*tempo.ChargeRequestParams)) *mpp.Challenge {
	t.Helper()
	params := tempo.ChargeRequestParams{
		Amount:    "1",
		Currency:  testCurrency,
		Recipient: testRecipient,
		ChainID:   42431,
		Zones:     &tempo.Zones{IDs: []uint32{3}},
	}
	if configure != nil {
		configure(&params)
	}
	return buildChallenge(t, params)
}

func TestZonePaysFromZoneOnChallengeChain(t *testing.T) {
	t.Parallel()
	for name, challenge := range map[string]func(t *testing.T) *mpp.Challenge{
		"listed zone": func(t *testing.T) *mpp.Challenge { return zoneChallenge(t, nil) },
		"any zone": func(t *testing.T) *mpp.Challenge {
			return zoneChallenge(t, func(p *tempo.ChargeRequestParams) { p.Zones = &tempo.Zones{Any: true} })
		},
		// MCP challenges are not HTTP headers, so their fields may hold line breaks.
		"line breaks in description": func(t *testing.T) *mpp.Challenge {
			c := zoneChallenge(t, nil)
			c.Description = "line one\nline two"
			return c
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			zoneRPC := &zoneTestRPC{mode: "fail"}
			method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
			_, err := method.CreateCredential(context.Background(), challenge(t))
			assert.ErrorContains(t, err, "zone used")
		})
	}
}

func TestZonePaysOnTempoWhenZoneIsNotUsable(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		zoneChainID int64
		configure   func(*Config)
		request     func(*tempo.ChargeRequestParams)
		expires     time.Duration
	}{
		"challenge does not accept the Zone":   {zoneChainID: 1_424_310_004},
		"Zone settles on another parent chain": {zoneChainID: 421_700_003},
		"challenge only accepts pull payments": {request: func(p *tempo.ChargeRequestParams) {
			p.SupportedModes = []tempo.ChargeMode{tempo.ChargeModePull}
		}},
		"client asks for pull mode": {configure: func(c *Config) { c.CredentialType = tempo.CredentialTypeTransaction }},
		"challenge has splits": {request: func(p *tempo.ChargeRequestParams) {
			p.Splits = []tempo.SplitParams{{Amount: "0.1", Recipient: testRecipient}}
		}},
		"challenge sets methodDetails.memo": {request: func(p *tempo.ChargeRequestParams) {
			p.Memo = "0x" + strings.Repeat("ab", 32)
		}},
		"challenge expires before the withdrawal could settle": {
			configure: func(c *Config) { c.Zone.SettlementTimeout = time.Minute },
			expires:   30 * time.Second,
		},
		"challenge leaves no time to send the withdrawal": {
			configure: func(c *Config) { c.Zone.SettlementTimeout = time.Minute },
			expires:   65 * time.Second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			zoneRPC := &zoneTestRPC{mode: "fail"}
			chainID := tc.zoneChainID
			if chainID == 0 {
				chainID = zoneTestChainID
			}
			method, _ := newZoneMethod(t, zoneRPC, chainID, tc.configure)
			challenge := zoneChallenge(t, tc.request)
			if tc.expires != 0 {
				challenge.Expires = mpp.ExpiresIn(tc.expires)
			}
			_, err := method.CreateCredential(context.Background(), challenge)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "zone used")
			assert.Zero(t, zoneRPC.callCount())
		})
	}
}

func TestZoneConfigValidation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		zone *Zone
		want string
	}{
		"negative settlement timeout":        {&Zone{RPC: &zoneTestRPC{}, ChainID: zoneTestChainID, SettlementTimeout: -time.Second}, "SettlementTimeout"},
		"zone ID of another chain":           {&Zone{RPC: &zoneTestRPC{}, ChainID: zoneTestChainID, ZoneID: 4}, "does not match Zone 3"},
		"missing RPC":                        {&Zone{ChainID: zoneTestChainID}, "RPC"},
		"missing chain ID":                   {&Zone{RPC: &zoneTestRPC{}}, "ChainID"},
		"unknown chain scheme":               {&Zone{RPC: &zoneTestRPC{}, ChainID: 42431}, "Zone ID"},
		"unknown parent chain":               {&Zone{RPC: &zoneTestRPC{}, ChainID: 42431, ZoneID: 3}, "ParentChainID"},
		"zone ID in chain ID range":          {&Zone{RPC: &zoneTestRPC{}, ChainID: 42431, ZoneID: 421_700_003, ParentChainID: 42431}, "invalid Zone ID"},
		"parent chain of another Zone chain": {&Zone{RPC: &zoneTestRPC{}, ChainID: zoneTestChainID, ParentChainID: tempo.ChainIDMainnet}, "does not match parent chain 42431"},
	} {
		_, err := New(Config{PrivateKey: testPrivateKey, Zone: tc.zone})
		assert.ErrorContains(t, err, tc.want, name)
	}
	_, err := New(Config{PrivateKey: testPrivateKey, Zone: &Zone{RPC: &zoneTestRPC{}, ChainID: 42431, ZoneID: 3, ParentChainID: 42431}})
	assert.NoError(t, err)
	_, err = New(Config{PrivateKey: testPrivateKey, Zone: &Zone{RPC: &zoneTestRPC{}, ChainID: zoneTestChainID, ParentChainID: tempo.ChainIDModerato}})
	assert.NoError(t, err)
}

func TestZoneCreatesCredentialFromSettledWithdrawal(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)

	payload, err := tempo.ParseChargeCredentialPayload(credential.Payload)
	require.NoError(t, err)
	require.Len(t, zoneRPC.sent, 1)
	signer, err := temposigner.NewSigner(testPrivateKey)
	require.NoError(t, err)
	txHash := crypto.Keccak256Hash(common.FromHex(zoneRPC.sent[0]))
	assert.Equal(t, tempo.ChargeCredentialPayload{
		Type:      tempo.CredentialTypeZone,
		Hash:      zoneTestSettlement,
		SenderTag: zone.SenderTag(signer.Address(), txHash, 1).Hex(),
		ZoneID:    3,
	}, payload)
	assert.Empty(t, credential.Source)
	// The method waited for the portal's event for this recipient and tag.
	assert.Equal(t, common.BytesToHash(common.HexToAddress(testRecipient).Bytes()).Hex(), tempoRPC.topics[1])
	assert.Equal(t, payload.SenderTag, tempoRPC.topics[2])

	// The withdrawal approves the amount plus fee and withdraws the amount to
	// the recipient with the challenge's memo, without a callback.
	raw := zoneRPC.sent[0]
	assert.Contains(t, []byte{27, 28}, common.FromHex(raw)[len(common.FromHex(raw))-1])
	tx, err := tempotx.Deserialize(raw)
	require.NoError(t, err)
	assert.Equal(t, big.NewInt(zoneTestChainID), tx.ChainID)
	require.Len(t, tx.Calls, 2)
	assert.Equal(t, common.HexToAddress(testCurrency), *tx.Calls[0].To)
	assert.Equal(t, fmt.Sprintf("0x095ea7b3%064x%064x", zone.OutboxAddress.Big(), 1_000_000+zoneTestFee), hexutil.Encode(tx.Calls[0].Data))
	assert.Equal(t, zone.OutboxAddress, *tx.Calls[1].To)
	values, err := zone.OutboxABI.Methods["requestWithdrawal"].Inputs.Unpack(tx.Calls[1].Data[4:])
	require.NoError(t, err)
	assert.Equal(t, common.HexToAddress(testCurrency), values[0])
	assert.Equal(t, common.HexToAddress(testRecipient), values[1])
	assert.Equal(t, "1000000", values[2].(*big.Int).String())
	memo := values[3].([32]byte)
	assert.True(t, tempo.VerifyAttributionChallenge(hexutil.Encode(memo[:]), challenge.ID))
	assert.True(t, tempo.VerifyAttributionServer(hexutil.Encode(memo[:]), challenge.Realm))
	assert.Equal(t, uint64(0), values[4])
	assert.Equal(t, signer.Address(), values[5])
}

func TestZoneResumesSettlementWaitWithoutWithdrawingAgain(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.Zone.SettlementTimeout = time.Nanosecond })
	tempoRPC.settled = false
	challenge := zoneChallenge(t, nil)

	_, err := method.CreateCredential(context.Background(), challenge)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, challenge.ID, pending.ChallengeID)
	assert.Same(t, challenge, pending.Challenge)
	assert.Equal(t, uint32(3), pending.ZoneID)
	assert.NotEmpty(t, pending.SenderTag)

	tempoRPC.mu.Lock()
	tempoRPC.settled = true
	tempoRPC.mu.Unlock()
	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Equal(t, pending.SenderTag, credential.Payload["senderTag"])
	assert.Len(t, zoneRPC.sent, 1)
}

// A retry of a challenge whose withdrawal settled after the first wait gave
// up searches from the first wait's start block, even after the Tempo head
// moved further than the lookback window.
func TestZoneResumedSettlementWaitSearchesFromFirstStartBlock(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.Zone.SettlementTimeout = time.Nanosecond })
	tempoRPC.settled = false
	tempoRPC.head = 10_000
	challenge := zoneChallenge(t, nil)

	_, err := method.CreateCredential(context.Background(), challenge)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)

	tempoRPC.mu.Lock()
	tempoRPC.settled = true
	tempoRPC.settledAt = 10_001
	tempoRPC.head = 10_001 + 7_200 + 7_200
	tempoRPC.ranges = nil
	tempoRPC.mu.Unlock()
	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Equal(t, zoneTestSettlement, credential.Payload["hash"])
	assert.Len(t, zoneRPC.sent, 1)
	tempoRPC.mu.Lock()
	defer tempoRPC.mu.Unlock()
	assert.Equal(t, [][2]uint64{{10_000 - 7_200, 10_000}, {10_001, 17_201}}, tempoRPC.ranges)
}

// A receipt status of 1 in any form is a withdrawal that went through.
func TestZoneAcceptsSuccessReceiptStatusForms(t *testing.T) {
	t.Parallel()
	for _, status := range []any{"0x01", "0X1", float64(1), json.Number("1")} {
		zoneRPC := &zoneTestRPC{mode: "ok", status: status}
		method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
		credential, err := method.CreateCredential(context.Background(), zoneChallenge(t, nil))
		require.NoError(t, err, "%v", status)
		assert.NotEmpty(t, credential.Payload["senderTag"], "%v", status)
	}
}

// A receipt without a status, or with one that is not 0 or 1, leaves the
// withdrawal's outcome unknown: a retry looks for the receipt again instead
// of withdrawing again.
func TestZoneDoesNotWithdrawAgainAfterReceiptWithUnknownStatus(t *testing.T) {
	t.Parallel()
	for _, configure := range []func(*zoneTestRPC){
		func(r *zoneTestRPC) { r.noStatus = true },
		func(r *zoneTestRPC) { r.status = "success" },
		func(r *zoneTestRPC) { r.status = "0x2" },
		func(r *zoneTestRPC) { r.status = "" },
	} {
		zoneRPC := &zoneTestRPC{mode: "ok"}
		configure(zoneRPC)
		method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
		challenge := zoneChallenge(t, nil)
		_, err := method.CreateCredential(context.Background(), challenge)
		var unknown *ZoneWithdrawalUnknownError
		require.ErrorAs(t, err, &unknown)
		assert.ErrorContains(t, err, "receipt status")
		_, err = method.CreateCredential(context.Background(), challenge)
		require.ErrorAs(t, err, &unknown)
		assert.Len(t, zoneRPC.sent, 1)

		zoneRPC.mu.Lock()
		zoneRPC.status, zoneRPC.noStatus = "0x1", false
		zoneRPC.mu.Unlock()
		_, err = method.CreateCredential(context.Background(), challenge)
		require.NoError(t, err)
		assert.Len(t, zoneRPC.sent, 1)
	}
}

func TestReceiptStatus(t *testing.T) {
	t.Parallel()
	for value, want := range map[any]uint64{"0x0": 0, "0x00": 0, "0x1": 1, "0x01": 1, float64(0): 0, float64(1): 1, json.Number("0"): 0} {
		status, ok := receiptStatus(value)
		assert.True(t, ok, "%v", value)
		assert.Equal(t, want, status, "%v", value)
	}
	for _, value := range []any{nil, "", "0x", "1", "0xzz", float64(-1), 1.5, true, json.Number("-1")} {
		_, ok := receiptStatus(value)
		assert.False(t, ok, "%v", value)
	}
}

func TestZoneDoesNotWithdrawAgainAfterUnknownOutcome(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "send"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	assert.ErrorContains(t, err, "Zone withdrawal outcome is unknown: transaction 0x")
	var unknown *ZoneWithdrawalUnknownError
	require.ErrorAs(t, err, &unknown)
	assert.Same(t, challenge, unknown.Challenge)
	assert.Contains(t, zoneRPC.calls, "eth_sendRawTransaction")
	// The method looked for the receipt of the signed transaction before it gave up.
	assert.Contains(t, zoneRPC.calls, "eth_getTransactionReceipt")
	// A retry looks for the receipt once more, without sending again.
	calls := zoneRPC.callCount()
	_, err = method.CreateCredential(context.Background(), challenge)
	assert.ErrorContains(t, err, "Zone withdrawal outcome is unknown")
	assert.ErrorContains(t, err, "connection lost")
	assert.Equal(t, calls+1, zoneRPC.callCount())
	assert.Len(t, zoneRPC.sent, 1)
}

// A withdrawal mined after the method stopped waiting for its receipt is
// resumed by a retry of the challenge: the retry finds the receipt and
// returns a credential without withdrawing again.
func TestZoneResumesWithdrawalWhoseReceiptAppearsLater(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "send"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	var unknown *ZoneWithdrawalUnknownError
	require.ErrorAs(t, err, &unknown)

	zoneRPC.mu.Lock()
	zoneRPC.mode = "ok"
	zoneRPC.mu.Unlock()
	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Equal(t, "zone", credential.Payload["type"])
	assert.NotEmpty(t, credential.Payload["senderTag"])
	assert.Len(t, zoneRPC.sent, 1)
	assert.Nil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(challenge)))
}

// A withdrawal whose late receipt shows a revert moved nothing, so a retry
// after that may withdraw again.
func TestZoneRetriesUnknownWithdrawalThatReverted(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "send"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	var unknown *ZoneWithdrawalUnknownError
	require.ErrorAs(t, err, &unknown)

	zoneRPC.mu.Lock()
	zoneRPC.mode = "revert"
	zoneRPC.mu.Unlock()
	_, err = method.CreateCredential(context.Background(), challenge)
	assert.ErrorContains(t, err, "reverted")
	assert.Len(t, zoneRPC.sent, 1)

	zoneRPC.mu.Lock()
	zoneRPC.mode = "ok"
	zoneRPC.mu.Unlock()
	_, err = method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Len(t, zoneRPC.sent, 2)
}

// Concurrent retries of an unknown withdrawal share one receipt lookup: the
// others wait for it and resume the same withdrawal.
func TestZoneConcurrentRetriesOfUnknownWithdrawalLookUpOnce(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "send"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	var unknown *ZoneWithdrawalUnknownError
	require.ErrorAs(t, err, &unknown)

	zoneRPC.mu.Lock()
	zoneRPC.mode = "ok"
	zoneRPC.looking = make(chan struct{}, 4)
	zoneRPC.release = make(chan struct{})
	receipts := zoneRPC.receipts
	zoneRPC.mu.Unlock()
	var wg sync.WaitGroup
	credentials := make([]*mpp.Credential, 3)
	errs := make([]error, 3)
	wg.Go(func() { credentials[0], errs[0] = method.CreateCredential(context.Background(), challenge) })
	<-zoneRPC.looking
	for i := 1; i < len(errs); i++ {
		wg.Go(func() { credentials[i], errs[i] = method.CreateCredential(context.Background(), challenge) })
	}
	// Give the other calls time to look up the receipt if they were going to.
	time.Sleep(100 * time.Millisecond)
	close(zoneRPC.release)
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err)
		assert.Equal(t, credentials[0].Payload["senderTag"], credentials[i].Payload["senderTag"])
	}
	zoneRPC.mu.Lock()
	defer zoneRPC.mu.Unlock()
	assert.Equal(t, 1, zoneRPC.receipts-receipts)
	assert.Len(t, zoneRPC.sent, 1)
}

// The pending withdrawal is keyed on the challenge's HMAC-bound fields, so
// the same challenge with another description, which nothing binds, does not
// withdraw again.
func TestZoneDoesNotWithdrawAgainForChallengeWithOtherDescription(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "send"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	require.ErrorContains(t, err, "Zone withdrawal outcome is unknown")
	calls := zoneRPC.callCount()
	described := *challenge
	described.Description = "another description"
	_, err = method.CreateCredential(context.Background(), &described)
	assert.ErrorContains(t, err, "Zone withdrawal outcome is unknown")
	// Only one receipt lookup, no new send.
	assert.Equal(t, calls+1, zoneRPC.callCount())
	assert.Len(t, zoneRPC.sent, 1)
}

func TestZoneRetriesRevertedWithdrawal(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "revert"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	for range 2 {
		_, err := method.CreateCredential(context.Background(), challenge)
		assert.ErrorContains(t, err, "reverted")
	}
	assert.Len(t, zoneRPC.sent, 2)
}

func TestZoneRetriesWithdrawalThatFailedBeforeSending(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "prepare"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "outcome is unknown")
	calls := zoneRPC.callCount()
	_, err = method.CreateCredential(context.Background(), challenge)
	require.Error(t, err)
	assert.Greater(t, zoneRPC.callCount(), calls)
	assert.NotContains(t, zoneRPC.calls, "eth_sendRawTransaction")
}

func TestZoneSharesOneWithdrawalBetweenConcurrentCalls(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "fail"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = method.CreateCredential(context.Background(), challenge)
		})
	}
	wg.Wait()
	for _, err := range errs {
		assert.ErrorContains(t, err, "zone used")
	}
	assert.Equal(t, 1, zoneRPC.callCount())
}

// Concurrent calls for challenges that differ only in their description
// share one withdrawal key, so they share one withdrawal: the second waits
// for the first's send instead of sending its own.
func TestZoneSharesOneWithdrawalBetweenConcurrentDescriptionVariants(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok", sending: make(chan struct{}, 2), release: make(chan struct{})}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	described := *challenge
	described.Description = "another description"
	var wg sync.WaitGroup
	credentials := make([]*mpp.Credential, 2)
	errs := make([]error, 2)
	wg.Go(func() { credentials[0], errs[0] = method.CreateCredential(context.Background(), challenge) })
	<-zoneRPC.sending
	wg.Go(func() { credentials[1], errs[1] = method.CreateCredential(context.Background(), &described) })
	// Give the second call time to send if it were going to.
	time.Sleep(100 * time.Millisecond)
	close(zoneRPC.release)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	assert.Len(t, zoneRPC.sent, 1)
	assert.Equal(t, credentials[0].Payload["senderTag"], credentials[1].Payload["senderTag"])
}

// A Zone can refuse a send, such as for insufficient funds, while it (or
// another node behind its RPC) holds the transaction pending: the method waits for its receipt rather than
// deciding nothing was withdrawn, which would let a retry withdraw again.
func TestZoneWaitsForPendingWithdrawalDespiteSendError(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "pending"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	method.zoneReceiptTimeout = 5 * time.Second
	credential, err := method.CreateCredential(context.Background(), zoneChallenge(t, nil))
	require.NoError(t, err)
	assert.Equal(t, "zone", credential.Payload["type"])
	assert.Len(t, zoneRPC.sent, 1)
}

// A pending withdrawal whose receipt never shows leaves its outcome unknown,
// so a retry does not withdraw again.
func TestZoneDoesNotWithdrawAgainWhilePendingDespiteSendError(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "stuck"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	for range 2 {
		_, err := method.CreateCredential(context.Background(), challenge)
		var unknown *ZoneWithdrawalUnknownError
		require.ErrorAs(t, err, &unknown)
		assert.ErrorContains(t, err, "insufficient funds")
	}
	assert.Len(t, zoneRPC.sent, 1)
}

// A Zone that answers the send with a refusal, such as insufficient funds,
// and shows neither the receipt nor the transaction does not prove nothing was
// withdrawn: another node behind a load-balanced or lagging RPC may have taken
// it. The outcome stays unknown, so a retry looks for the receipt without
// withdrawing again, as in mppx.
func TestZoneDoesNotWithdrawAgainAfterTheZoneRefusedTheSend(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "reject"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	for range 2 {
		_, err := method.CreateCredential(context.Background(), challenge)
		var unknown *ZoneWithdrawalUnknownError
		require.ErrorAs(t, err, &unknown)
		assert.ErrorContains(t, err, "insufficient funds")
	}
	assert.Len(t, zoneRPC.sent, 1)
	assert.NotContains(t, zoneRPC.calls, "eth_getTransactionByHash")
}

// A JSON-RPC send error that names no reason the Zone refused the
// transaction leaves its outcome unknown even when the Zone shows neither
// its receipt nor the transaction: a load-balanced or still-indexing Zone
// may not show a transaction it took yet. A retry looks for the receipt once
// without withdrawing again.
func TestZoneDoesNotWithdrawAgainAfterUnrecognizedSendError(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "internal"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	var unknown *ZoneWithdrawalUnknownError
	require.ErrorAs(t, err, &unknown)
	assert.ErrorContains(t, err, "internal error")
	calls := zoneRPC.callCount()
	_, err = method.CreateCredential(context.Background(), challenge)
	require.ErrorAs(t, err, &unknown)
	assert.ErrorContains(t, err, "internal error")
	assert.Equal(t, calls+1, zoneRPC.callCount())
	assert.Equal(t, "eth_getTransactionReceipt", zoneRPC.calls[len(zoneRPC.calls)-1])
	assert.Len(t, zoneRPC.sent, 1)
}

// A Zone can answer a send it took with a JSON-RPC error, such as "nonce too
// low" once the transaction is included, or reth's "already imported": the
// withdrawal's receipt shows it was taken, so it pays the challenge rather
// than failing as if nothing were withdrawn, which would let a retry pay again.
func TestZoneUsesWithdrawalTheZoneTookDespiteSendError(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"nonce", "imported"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			zoneRPC := &zoneTestRPC{mode: mode}
			method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
			challenge := zoneChallenge(t, nil)
			credential, err := method.CreateCredential(context.Background(), challenge)
			require.NoError(t, err)
			assert.Equal(t, "zone", credential.Payload["type"])
			assert.Len(t, zoneRPC.sent, 1)
		})
	}
}

// A credential too large to send is refused before anything is withdrawn.
func TestZoneRefusesOversizedCredentialBeforeWithdrawing(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	challenge.Opaque = map[string]string{"pad": strings.Repeat("a", 70_000)}
	_, err := method.CreateCredential(context.Background(), challenge)
	require.Error(t, err)
	assert.Zero(t, zoneRPC.callCount())
}

// The withdrawal pays gas in Config.FeeToken but still moves the currency.
func TestZonePaysGasInConfiguredFeeToken(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.FeeToken = tempo.OUSDAddress })
	_, err := method.CreateCredential(context.Background(), zoneChallenge(t, nil))
	require.NoError(t, err)
	require.Len(t, zoneRPC.sent, 1)
	tx, err := tempotx.Deserialize(zoneRPC.sent[0])
	require.NoError(t, err)
	assert.Equal(t, common.HexToAddress(tempo.OUSDAddress), tx.FeeToken)
	require.Len(t, tx.Calls, 2)
	assert.Equal(t, common.HexToAddress(testCurrency), *tx.Calls[0].To)
}

// A Zone withdrawal is valid only until the challenge expiry less the
// settlement timeout: if the Zone includes it late, it cannot move funds once
// its settlement could no longer finish before the challenge expires.
func TestZoneWithdrawalExpiresBeforeChallengeSettlementDeadline(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.Zone.SettlementTimeout = time.Minute })
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	require.Len(t, zoneRPC.sent, 1)
	tx, err := tempotx.Deserialize(zoneRPC.sent[0])
	require.NoError(t, err)
	expiry, err := mpp.ParseExpires(challenge.Expires)
	require.NoError(t, err)
	assert.Equal(t, uint64(expiry.Add(-time.Minute).Unix()), tx.ValidBefore)
	assert.Zero(t, tx.NonceKey.Sign(), "a Zone withdrawal keeps its sequential nonce")
}

func TestZoneValidBefore(t *testing.T) {
	t.Parallel()
	validBefore, err := zoneValidBefore("", time.Minute)
	require.NoError(t, err)
	assert.Zero(t, validBefore)
	validBefore, err = zoneValidBefore("2026-01-01T00:01:00Z", time.Minute)
	require.NoError(t, err)
	assert.Equal(t, uint64(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()), validBefore)
	_, err = zoneValidBefore("not a time", time.Minute)
	assert.Error(t, err)
}

// A successful receipt that does not show the signed withdrawal (no
// WithdrawalRequested event, one that does not decode or does not match the
// signed sender, token, recipient, amount or memo, or a receipt of another
// transaction) leaves the withdrawal's outcome unknown: a retry looks for the
// receipt again, and resumes the withdrawal once it shows it, without
// withdrawing again.
func TestZoneDoesNotWithdrawAgainAfterReceiptWithoutMatchingEvent(t *testing.T) {
	t.Parallel()
	for _, event := range []string{"garbled", "sender", "token", "to", "amount", "memo", "hash"} {
		t.Run(event, func(t *testing.T) {
			t.Parallel()
			zoneRPC := &zoneTestRPC{mode: "ok", event: event}
			method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
			challenge := zoneChallenge(t, nil)
			_, err := method.CreateCredential(context.Background(), challenge)
			var unknown *ZoneWithdrawalUnknownError
			require.ErrorAs(t, err, &unknown)
			require.Len(t, zoneRPC.sent, 1)
			assert.Equal(t, crypto.Keccak256Hash(common.FromHex(zoneRPC.sent[0])).Hex(), unknown.TransactionHash)

			zoneRPC.mu.Lock()
			receipts := zoneRPC.receipts
			zoneRPC.mu.Unlock()
			_, err = method.CreateCredential(context.Background(), challenge)
			require.ErrorAs(t, err, &unknown)
			zoneRPC.mu.Lock()
			assert.Equal(t, receipts+1, zoneRPC.receipts, "a retry looks for the receipt again")
			zoneRPC.event = ""
			zoneRPC.mu.Unlock()
			assert.Len(t, zoneRPC.sent, 1)

			credential, err := method.CreateCredential(context.Background(), challenge)
			require.NoError(t, err)
			assert.Equal(t, "zone", credential.Payload["type"])
			assert.Len(t, zoneRPC.sent, 1)
		})
	}
}

// The method looks for the receipt of the transaction it signed, whatever
// hash the Zone answers the send with.
func TestZoneLooksUpReceiptOfSignedTransaction(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok", answerHash: common.HexToHash("0x02").Hex()}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	credential, err := method.CreateCredential(context.Background(), zoneChallenge(t, nil))
	require.NoError(t, err)
	require.Len(t, zoneRPC.sent, 1)
	signer, err := temposigner.NewSigner(testPrivateKey)
	require.NoError(t, err)
	txHash := crypto.Keccak256Hash(common.FromHex(zoneRPC.sent[0]))
	assert.Equal(t, zone.SenderTag(signer.Address(), txHash, 1).Hex(), credential.Payload["senderTag"])
}

// Preparing the withdrawal can take long enough that it could no longer
// settle before the challenge expires: the method checks the expiry again
// just before sending and sends nothing.
func TestZoneRechecksExpiryBeforeSending(t *testing.T) {
	t.Parallel()
	clock := &fakeClock{now: time.Now()}
	zoneRPC := &zoneTestRPC{mode: "ok", onNonce: func() { clock.Advance(4 * time.Minute) }}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.Zone.SettlementTimeout = time.Minute })
	method.now = clock.Now
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	require.ErrorIs(t, err, ErrZoneChallengeExpiresTooSoon)
	assert.Contains(t, zoneRPC.calls, "eth_getTransactionCount")
	assert.NotContains(t, zoneRPC.calls, "eth_sendRawTransaction")
	assert.Empty(t, zoneRPC.sent)
	assert.Nil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(challenge)))
}

// Concurrent payments of different challenges from one Zone signer read the
// Zone nonce one after the other, so each withdrawal signs its own nonce and
// both are included.
func TestZoneConcurrentPaymentsOfDifferentChallengesUseDistinctNonces(t *testing.T) {
	t.Parallel()
	// The pause widens the window between the nonce lookup and the send in
	// which another payment could read the same nonce.
	zoneRPC := &zoneTestRPC{mode: "ok", trackNonce: true, onNonce: func() { time.Sleep(20 * time.Millisecond) }}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenges := []*mpp.Challenge{zoneChallenge(t, nil), zoneChallenge(t, func(p *tempo.ChargeRequestParams) { p.Amount = "2" })}
	require.NotEqual(t, challenges[0].ID, challenges[1].ID)
	var wg sync.WaitGroup
	credentials := make([]*mpp.Credential, len(challenges))
	errs := make([]error, len(challenges))
	for i := range challenges {
		wg.Go(func() {
			credentials[i], errs[i] = method.CreateCredential(context.Background(), challenges[i])
		})
	}
	wg.Wait()
	for i := range challenges {
		require.NoError(t, errs[i])
		require.NotNil(t, credentials[i])
	}
	require.Len(t, zoneRPC.sent, 2)
	nonces := map[uint64]bool{}
	for _, raw := range zoneRPC.sent {
		tx, err := tempotx.Deserialize(raw)
		require.NoError(t, err)
		nonces[tx.Nonce] = true
	}
	assert.Equal(t, map[uint64]bool{0: true, 1: true}, nonces)
}

// A payment waiting for the nonce lock that is canceled sends nothing, so
// the challenge may be paid again.
func TestZoneCancelledWaitForNonceLockSendsNothing(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	method.zone.nonceLock <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(ctx, challenge)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, zoneRPC.sent)
	assert.Nil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(challenge)))
	<-method.zone.nonceLock
	_, err = method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Len(t, zoneRPC.sent, 1)
}

// A withdrawal whose payout bounced on Tempo returns
// *ZoneWithdrawalBouncedError without a credential, and paying the challenge
// again withdraws again.
func TestZoneBouncedWithdrawalFailsAndMayBePaidAgain(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	tempoRPC.bounced = true
	challenge := zoneChallenge(t, nil)
	credential, err := method.CreateCredential(context.Background(), challenge)
	require.Nil(t, credential)
	var bounced *ZoneWithdrawalBouncedError
	require.ErrorAs(t, err, &bounced)
	assert.ErrorContains(t, err, "bounced")
	signer, err := temposigner.NewSigner(testPrivateKey)
	require.NoError(t, err)
	require.Len(t, zoneRPC.sent, 1)
	senderTag := zone.SenderTag(signer.Address(), crypto.Keccak256Hash(common.FromHex(zoneRPC.sent[0])), 1).Hex()
	assert.Equal(t, &ZoneWithdrawalBouncedError{ChallengeID: challenge.ID, SenderTag: senderTag, ZoneID: 3}, bounced)
	assert.Nil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(challenge)))

	tempoRPC.mu.Lock()
	tempoRPC.bounced = false
	tempoRPC.mu.Unlock()
	credential, err = method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	require.NotNil(t, credential)
	assert.Len(t, zoneRPC.sent, 2)
}

// A retry of a challenge whose withdrawal is pending does not run the
// payment policy again: the withdrawal was authorized when it was sent.
func TestZoneResumedPaymentDoesNotRerunPolicy(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	var mu sync.Mutex
	authorized := 0
	method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) {
		c.Zone.SettlementTimeout = time.Nanosecond
		c.PaymentPolicy = func(context.Context, tempo.ChargeRequest) error {
			mu.Lock()
			defer mu.Unlock()
			authorized++
			return nil
		}
	})
	tempoRPC.settled = false
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)

	tempoRPC.mu.Lock()
	tempoRPC.settled = true
	tempoRPC.mu.Unlock()
	_, err = method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Equal(t, 1, authorized)
	assert.Len(t, zoneRPC.sent, 1)
}

// A request whose deadline leaves too little time to find the receipt sends
// no withdrawal.
func TestZoneRefusesToSendCloseToTheRequestDeadline(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := method.CreateCredential(ctx, challenge)
	require.ErrorIs(t, err, ErrZoneDeadlineTooSoon)
	assert.NotContains(t, zoneRPC.calls, "eth_sendRawTransaction")
	assert.Empty(t, zoneRPC.sent)
	assert.Nil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(challenge)))
}

// Concurrent payments of one challenge share one withdrawal, and the policy
// authorizes it once: only the call that sends it runs the policy.
func TestZoneConcurrentPaymentsOfOneChallengeRunPolicyOnce(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	var mu sync.Mutex
	authorized := 0
	entered := make(chan struct{})
	release := make(chan struct{})
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) {
		c.PaymentPolicy = func(context.Context, tempo.ChargeRequest) error {
			mu.Lock()
			authorized++
			first := authorized == 1
			mu.Unlock()
			if first {
				// Hold the first payment's claim until the others wait on it.
				close(entered)
				<-release
			}
			return nil
		}
	})
	challenge := zoneChallenge(t, nil)
	var wg sync.WaitGroup
	pay := func() {
		defer wg.Done()
		_, err := method.CreateCredential(context.Background(), challenge)
		assert.NoError(t, err)
	}
	wg.Add(1)
	go pay()
	<-entered
	for range 7 {
		wg.Add(1)
		go pay()
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	assert.Equal(t, 1, authorized)
	assert.Len(t, zoneRPC.sent, 1)
}

// A withdrawal the policy refused leaves nothing pending, so the next
// payment of the challenge runs the policy again before sending.
func TestZonePolicyRefusalSendsNothingAndIsAskedAgain(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	var mu sync.Mutex
	authorized := 0
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) {
		c.PaymentPolicy = func(context.Context, tempo.ChargeRequest) error {
			mu.Lock()
			defer mu.Unlock()
			authorized++
			if authorized == 1 {
				return errors.New("over budget")
			}
			return nil
		}
	})
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	require.ErrorContains(t, err, "payment rejected by policy")
	assert.Empty(t, zoneRPC.sent)
	assert.Nil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(challenge)))

	_, err = method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Equal(t, 2, authorized)
	assert.Len(t, zoneRPC.sent, 1)
}

// A withdrawal whose receipt appeared only long after the send is searched
// for on Tempo from the head when it was sent, so a settlement since then is
// still found.
func TestZoneLateReceiptSearchesFromTheSendStartBlock(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "send"}
	method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	tempoRPC.head = 10_000
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	var unknown *ZoneWithdrawalUnknownError
	require.ErrorAs(t, err, &unknown)

	zoneRPC.mu.Lock()
	zoneRPC.mode = "ok"
	zoneRPC.mu.Unlock()
	tempoRPC.mu.Lock()
	tempoRPC.settledAt = 10_001
	tempoRPC.head = 10_001 + 7_200 + 7_200
	tempoRPC.ranges = nil
	tempoRPC.mu.Unlock()
	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Equal(t, zoneTestSettlement, credential.Payload["hash"])
	assert.Len(t, zoneRPC.sent, 1)
	tempoRPC.mu.Lock()
	defer tempoRPC.mu.Unlock()
	require.NotEmpty(t, tempoRPC.ranges)
	assert.Equal(t, uint64(10_000-7_200), tempoRPC.ranges[0][0])
}

// A panicking payment policy sends nothing and leaves the challenge payable.
func TestZonePolicyPanicLeavesChallengePayable(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	var mu sync.Mutex
	calls := 0
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) {
		c.PaymentPolicy = func(context.Context, tempo.ChargeRequest) error {
			mu.Lock()
			calls++
			first := calls == 1
			mu.Unlock()
			if first {
				panic("policy bug")
			}
			return nil
		}
	})
	challenge := zoneChallenge(t, nil)
	assert.Panics(t, func() { _, _ = method.CreateCredential(context.Background(), challenge) })
	assert.Empty(t, zoneRPC.sent)
	assert.Nil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(challenge)))

	_, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Len(t, zoneRPC.sent, 1)
}

// A withdrawal fee above Zone.MaxWithdrawalFee is refused before signing.
func TestZoneRefusesWithdrawalFeeAboveMax(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.Zone.MaxWithdrawalFee = big.NewInt(zoneTestFee - 1) })
	_, err := method.CreateCredential(context.Background(), zoneChallenge(t, nil))
	require.ErrorIs(t, err, ErrZoneWithdrawalFeeTooHigh)
	assert.Empty(t, zoneRPC.sent)

	zoneRPC = &zoneTestRPC{mode: "ok"}
	method, _ = newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.Zone.MaxWithdrawalFee = big.NewInt(zoneTestFee) })
	_, err = method.CreateCredential(context.Background(), zoneChallenge(t, nil))
	require.NoError(t, err)
	assert.Len(t, zoneRPC.sent, 1)

	_, err = New(Config{PrivateKey: testPrivateKey, RPC: &zoneTestTempoRPC{}, PaymentPolicy: allowAll,
		Zone: &Zone{RPC: &zoneTestRPC{}, ChainID: zoneTestChainID, MaxWithdrawalFee: big.NewInt(-1)}})
	assert.ErrorContains(t, err, "MaxWithdrawalFee must not be negative")
}

// zoneTermsChallenge returns a challenge for the zone payment of
// zoneChallenge, with its own expiry and issuance nonce: a new challenge for
// the same terms.
func zoneTermsChallenge(t *testing.T, expires time.Time, nonce string, configure func(*tempo.ChargeRequestParams), opts ...mpp.ChallengeOption) *mpp.Challenge {
	t.Helper()
	params := tempo.ChargeRequestParams{
		Amount:    "1",
		Currency:  testCurrency,
		Recipient: testRecipient,
		ChainID:   42431,
		Zones:     &tempo.Zones{IDs: []uint32{3}},
	}
	if configure != nil {
		configure(&params)
	}
	request, err := tempo.NormalizeChargeRequest(params)
	require.NoError(t, err)
	opts = append([]mpp.ChallengeOption{
		mpp.WithExpires(expires.UTC().Format(time.RFC3339Nano)),
		mpp.WithMeta(map[string]string{"_mppx_nonce": nonce, "_mppx_scope": "GET /paid"}),
	}, opts...)
	return mpptest.NewChallenge("secret-key", testRealm, tempo.MethodName, tempo.IntentCharge, request.Map(), opts...)
}

// zonePendingFirst sends a withdrawal for a first challenge from origin that
// does not settle in time, leaving it outstanding.
func zonePendingFirst(t *testing.T, origin string, opts ...mpp.ChallengeOption) (*Method, *zoneTestRPC, *zoneTestTempoRPC, *mpp.Challenge) {
	t.Helper()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.Zone.SettlementTimeout = time.Nanosecond })
	tempoRPC.settled = false
	first := zoneTermsChallenge(t, time.Now().Add(5*time.Minute), "first", nil, opts...)
	_, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), origin), first)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)
	require.NotEmpty(t, pending.TransactionHash)
	require.ErrorIs(t, err, paymentctx.ErrSettlementPending)
	require.Len(t, zoneRPC.sent, 1)
	tempoRPC.mu.Lock()
	tempoRPC.settled = true
	tempoRPC.mu.Unlock()
	return method, zoneRPC, tempoRPC, first
}

// A new challenge for the terms an outstanding withdrawal pays, from the
// origin that issued its challenge, resumes it: the credential pays the
// first challenge, and nothing is sent again.
func TestZoneNewChallengeWithSameTermsResumesWithdrawal(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	second := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "second", nil)
	require.NotEqual(t, first.ID, second.ID)

	credential, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), second)
	require.NoError(t, err)
	assert.Equal(t, first.ID, credential.Challenge.ID)
	assert.Len(t, zoneRPC.sent, 1)

	// The credential paid the terms once: the next challenge pays again.
	third := zoneTermsChallenge(t, time.Now().Add(7*time.Minute), "third", nil)
	credential, err = method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), third)
	require.NoError(t, err)
	assert.Equal(t, third.ID, credential.Challenge.ID)
	assert.Len(t, zoneRPC.sent, 2)
}

func TestZoneNewDigestEncodingResumesWithdrawal(t *testing.T) {
	t.Parallel()
	const origin = "https://api.example.com"
	digest := mpp.ComputeBodyDigest([]byte("body"))
	for _, legacyFirst := range []bool{true, false} {
		firstDigest, secondDigest := digest, strings.ReplaceAll(digest, ":", "")
		if legacyFirst {
			firstDigest, secondDigest = secondDigest, firstDigest
		}
		method, zoneRPC, _, first := zonePendingFirst(t, origin, mpp.WithDigest(firstDigest))
		second := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "second", nil, mpp.WithDigest(secondDigest))
		credential, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), origin), second)
		require.NoError(t, err)
		assert.Equal(t, first.ID, credential.Challenge.ID)
		assert.Len(t, zoneRPC.sent, 1)
	}
}

// A new challenge that differs from the first only by the expiry grace
// marker, which servers ignore when comparing terms, resumes the outstanding
// withdrawal rather than withdrawing again.
func TestZoneNewChallengeWithExpiryGraceMarkerResumesWithdrawal(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	second := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "second", nil)
	second.Opaque[challengemeta.ExpiryGraceKey] = challengemeta.ExpiryGraceValue
	require.Equal(t, zoneWithdrawalTerms(first, 3), zoneWithdrawalTerms(second, 3))

	credential, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), second)
	require.NoError(t, err)
	assert.Equal(t, first.ID, credential.Challenge.ID)
	assert.Len(t, zoneRPC.sent, 1)
}

// A new challenge for those terms from another origin, or one the caller did
// not verify, fails closed with no network call, naming the first challenge.
func TestZoneNewChallengeWithSameTermsFromOtherOriginFailsClosed(t *testing.T) {
	t.Parallel()
	for name, origin := range map[string]string{"other origin": "https://evil.example", "unknown origin": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
			calls := zoneRPC.callCount()
			second := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "second", nil)

			_, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), origin), second)
			var pending *ZoneSettlementPendingError
			require.ErrorAs(t, err, &pending)
			assert.Equal(t, first.ID, pending.ChallengeID)
			assert.Empty(t, pending.SenderTag)
			assert.Empty(t, pending.TransactionHash)
			assert.NotContains(t, pending.Error(), "withdrawal 0x")
			assert.Equal(t, calls, zoneRPC.callCount())
			assert.Len(t, zoneRPC.sent, 1)
		})
	}
}

// The first challenge itself is refused from a known origin other than the
// one that issued it, but resumes from an unknown one.
func TestZoneOwnChallengeFromOtherKnownOriginFailsClosed(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	_, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://evil.example"), first)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, first.ID, pending.ChallengeID)

	credential, err := method.CreateCredential(context.Background(), first)
	require.NoError(t, err)
	assert.Equal(t, first.ID, credential.Challenge.ID)
	assert.Len(t, zoneRPC.sent, 1)
}

// Expiry does not establish whether funds moved: both the original
// challenge and a fresh challenge for its terms must fail closed.
func TestZoneWithdrawalPastRedemptionWindowFailsClosed(t *testing.T) {
	t.Parallel()
	method, zoneRPC, tempoRPC, first := zonePendingFirst(t, "https://api.example.com")
	tempoRPC.settled = false
	expires, err := mpp.ParseExpires(first.Expires)
	require.NoError(t, err)
	now := expires.Add(zone.RedemptionGrace)
	method.now = func() time.Time { return now }
	calls := zoneRPC.callCount()

	_, err = method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), first)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, first.ID, pending.ChallengeID)
	assert.Equal(t, calls, zoneRPC.callCount())
	assert.Len(t, zoneRPC.sent, 1)

	second := zoneTermsChallenge(t, now.Add(10*time.Minute), "second", nil)
	_, err = method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), second)
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, first.ID, pending.ChallengeID)
	assert.Equal(t, calls, zoneRPC.callCount())
	assert.Len(t, zoneRPC.sent, 1)
	assert.NotNil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(first)))
}

// A credential made after its challenge expired keeps the withdrawal
// outstanding, so the next challenge for its terms resumes it rather than
// paying again.
func TestZoneCredentialAfterExpiryKeepsWithdrawalOutstanding(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	expires, err := mpp.ParseExpires(first.Expires)
	require.NoError(t, err)
	method.now = func() time.Time { return expires.Add(time.Minute) }

	credential, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), first)
	require.NoError(t, err)
	assert.Equal(t, first.ID, credential.Challenge.ID)
	assert.NotNil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(first)))
	assert.Len(t, zoneRPC.sent, 1)
}

// A challenge for other terms to the recipient an outstanding withdrawal may
// already have paid never withdraws again: a retry whose amount changed is
// still the same payment. Only the origin that issued the withdrawal's
// challenge learns its transaction hash, and retrying that challenge still
// resumes it.
func TestZoneChallengeWithOtherAmountFailsClosedWhileWithdrawalIsUnresolved(t *testing.T) {
	t.Parallel()
	for name, origin := range map[string]string{"same origin": "https://api.example.com", "unknown origin": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
			other := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "second", func(p *tempo.ChargeRequestParams) { p.Amount = "2" })
			// Without the call's origin, a withdrawal from a known origin
			// holds back nothing, so the spending approval runs up front.
			require.False(t, method.ResumesPayment(paymentctx.Marker{}, other))

			_, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), origin), other)
			var pending *ZoneSettlementPendingError
			require.ErrorAs(t, err, &pending)
			assert.Equal(t, first.ID, pending.ChallengeID)
			assert.Equal(t, origin != "", pending.TransactionHash != "")
			assert.Len(t, zoneRPC.sent, 1)

			credential, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), first)
			require.NoError(t, err)
			assert.Equal(t, first.ID, credential.Challenge.ID)
			assert.Len(t, zoneRPC.sent, 1)
		})
	}
}

// Whether a withdrawal holds back other terms depends on the call's origin,
// so a short-lived challenge for other terms from another known origin is
// paid on Tempo, as with nothing outstanding, instead of being sent to the
// Zone and failing there. From the withdrawal's own origin it is held back.
func TestZoneOtherTermsExpiringSoonFromAnotherOriginPaysOnTempo(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	other := zoneTermsChallenge(t, time.Now().Add(5*time.Second), "second", func(p *tempo.ChargeRequestParams) { p.Amount = "2" })
	assert.False(t, method.ResumesPayment(paymentctx.Marker{}, other))
	assert.False(t, method.AddsFee(paymentctx.Marker{}, other))
	assert.True(t, method.CanHandleChallenge(other))
	request, err := tempo.ParseChargeRequest(other.Request)
	require.NoError(t, err)
	paysFromZone, err := method.paysFromZoneFrom(other, request, method.zone.parentChainID, "https://other.example", true)
	require.NoError(t, err)
	assert.False(t, paysFromZone)

	_, err = method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://other.example"), other)
	assert.NotErrorIs(t, err, ErrZoneChallengeExpiresTooSoon)
	var pending *ZoneSettlementPendingError
	assert.False(t, errors.As(err, &pending))
	assert.Len(t, zoneRPC.sent, 1)

	_, err = method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), other)
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, first.ID, pending.ChallengeID)
	assert.Len(t, zoneRPC.sent, 1)
}

// A withdrawal with no origin, such as one paid over MCP, holds back other
// terms from every origin. A held-back challenge resumes nothing: one the
// Zone would pay leaves the client's spending approval, with the fee, to the
// method (AddsFee), and a pull-only one is approved up front, so a refusal
// fails the request rather than paying a later offer.
func TestZoneOriginlessWithdrawalHoldsBackOtherTermsForEveryOrigin(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "")
	other := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "second", func(p *tempo.ChargeRequestParams) { p.Amount = "2" })
	assert.False(t, method.ResumesPayment(paymentctx.Marker{}, other))
	assert.True(t, method.AddsFee(paymentctx.Marker{}, other))
	pull := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "pull", func(p *tempo.ChargeRequestParams) {
		p.Amount = "2"
		p.SupportedModes = []tempo.ChargeMode{tempo.ChargeModePull}
	})
	assert.False(t, method.ResumesPayment(paymentctx.Marker{}, pull))
	assert.False(t, method.AddsFee(paymentctx.Marker{}, pull))
	_, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://other.example"), other)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, first.ID, pending.ChallengeID)
	assert.Empty(t, pending.TransactionHash)
	assert.Len(t, zoneRPC.sent, 1)
}

// A retry the Zone cannot pay, such as a pull-only one, is not paid on
// Tempo either while a withdrawal for other terms to its recipient is
// unresolved, unless it comes from another known origin.
func TestZoneOtherTermsHeldBackWhenRetryCannotPayFromZone(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	pull := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "pull", func(p *tempo.ChargeRequestParams) {
		p.Amount = "2"
		p.SupportedModes = []tempo.ChargeMode{tempo.ChargeModePull}
	})
	noZone := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "no-zone", func(p *tempo.ChargeRequestParams) {
		p.Amount = "2"
		p.Zones = nil
	})
	for _, challenge := range []*mpp.Challenge{pull, noZone} {
		_, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), challenge)
		var pending *ZoneSettlementPendingError
		require.ErrorAs(t, err, &pending)
		assert.Equal(t, first.ID, pending.ChallengeID)
	}
	assert.Len(t, zoneRPC.sent, 1)

	_, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://other.example"), pull)
	var pending *ZoneSettlementPendingError
	assert.False(t, errors.As(err, &pending))
}

// A retry that spells the recipient another way ParseChargeRequest accepts
// (here without the 0x prefix) names the same recipient.
func TestZoneOtherTermsHeldBackForRecipientInAnotherSpelling(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	template := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "second", func(p *tempo.ChargeRequestParams) { p.Amount = "2" })
	request := maps.Clone(template.Request)
	request["recipient"] = strings.ToUpper(strings.TrimPrefix(testRecipient, "0x"))
	other := mpptest.NewChallenge("secret-key", testRealm, tempo.MethodName, tempo.IntentCharge, request,
		mpp.WithExpires(template.Expires), mpp.WithMeta(map[string]string{"_mppx_nonce": "second", "_mppx_scope": "GET /paid"}))
	_, err := tempo.ParseChargeRequest(other.Request)
	require.NoError(t, err)

	_, err = method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), other)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, first.ID, pending.ChallengeID)
	assert.Len(t, zoneRPC.sent, 1)
}

// Other terms from another known origin, or to another recipient, are
// another payment.
func TestZoneChallengeWithOtherTermsForAnotherOriginOrRecipientWithdraws(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, _ := zonePendingFirst(t, "https://api.example.com")
	other := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "second", func(p *tempo.ChargeRequestParams) { p.Amount = "2" })
	credential, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://other.example"), other)
	require.NoError(t, err)
	assert.Equal(t, other.ID, credential.Challenge.ID)
	assert.Len(t, zoneRPC.sent, 2)

	elsewhere := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "third", func(p *tempo.ChargeRequestParams) {
		p.Amount = "3"
		p.Recipient = "0x3333333333333333333333333333333333333333"
	})
	credential, err = method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), elsewhere)
	require.NoError(t, err)
	assert.Equal(t, elsewhere.ID, credential.Challenge.ID)
	assert.Len(t, zoneRPC.sent, 3)
}

// A withdrawal past its redemption window keeps holding back other terms to
// its recipient until ResetZoneWithdrawal forgets it.
func TestZoneExpiredWithdrawalBlocksOtherTermsUntilReset(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	method.now = func() time.Time { return time.Now().Add(time.Hour) }
	other := zoneTermsChallenge(t, time.Now().Add(2*time.Hour), "second", func(p *tempo.ChargeRequestParams) { p.Amount = "2" })
	_, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), other)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, first.ID, pending.ChallengeID)
	assert.Len(t, zoneRPC.sent, 1)

	require.NoError(t, method.ResetZoneWithdrawal(first, pending.TransactionHash))
	credential, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), other)
	require.NoError(t, err)
	assert.Equal(t, other.ID, credential.Challenge.ID)
	assert.Len(t, zoneRPC.sent, 2)
}

func TestZoneWithdrawalTerms(t *testing.T) {
	t.Parallel()
	expires := time.Now().Add(5 * time.Minute)
	first := zoneTermsChallenge(t, expires, "a", nil)
	second := zoneTermsChallenge(t, expires.Add(time.Minute), "b", nil)
	assert.Equal(t, zoneWithdrawalTerms(first, 3), zoneWithdrawalTerms(second, 3))
	assert.NotEqual(t, zoneWithdrawalTerms(first, 3), zoneWithdrawalTerms(first, 4))

	scoped := zoneTermsChallenge(t, expires, "a", nil)
	scoped.Opaque = map[string]string{"_mppx_nonce": "a", "_mppx_scope": "GET /other"}
	assert.NotEqual(t, zoneWithdrawalTerms(first, 3), zoneWithdrawalTerms(scoped, 3))
	assert.Contains(t, zoneWithdrawalTerms(first, 3), "_mppx_scope")
	assert.NotContains(t, zoneWithdrawalTerms(first, 3), "_mppx_nonce")

	marked := zoneTermsChallenge(t, expires, "c", nil)
	marked.Opaque[challengemeta.ExpiryGraceKey] = challengemeta.ExpiryGraceValue
	marked.Opaque[challengemeta.LegacyNonceKey] = "d"
	assert.Equal(t, zoneWithdrawalTerms(first, 3), zoneWithdrawalTerms(marked, 3))
}

// The policy sees the amount plus the withdrawal fee, so its caps include
// the fee; a refusal sends nothing and leaves the challenge payable.
func TestZoneWithdrawalFeeCountsAgainstPolicyCaps(t *testing.T) {
	t.Parallel()
	const amount, decimals = 1_000_000, 6
	cases := []struct {
		name    string
		policy  PaymentPolicy
		allowed bool
	}{
		{"atomic below total", MaxAtomicAmount(testCurrency, big.NewInt(amount+zoneTestFee-1)), false},
		{"amount below total", MaxAmount(testCurrency, "1.000999", decimals), false},
		{"atomic equals total", MaxAtomicAmount(testCurrency, big.NewInt(amount+zoneTestFee)), true},
		{"amount equals total", MaxAmount(testCurrency, "1.001", decimals), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			zoneRPC := &zoneTestRPC{mode: "ok"}
			method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.PaymentPolicy = tc.policy })
			challenge := zoneChallenge(t, func(p *tempo.ChargeRequestParams) { p.Decimals = decimals })
			_, err := method.CreateCredential(context.Background(), challenge)
			if tc.allowed {
				require.NoError(t, err)
				assert.Len(t, zoneRPC.sent, 1)
				return
			}
			require.ErrorContains(t, err, "charge amount plus Zone withdrawal fee")
			assert.Empty(t, zoneRPC.sent)
			assert.Nil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(challenge)))
		})
	}
}

// A credential returned after its challenge expired is reused only for that
// challenge: a new challenge with the same terms fails closed, naming the
// paid challenge and the withdrawal's sender tag, without any network call,
// even after the redemption window ends.
func TestZoneLateCredentialIsReusedOnlyForItsChallenge(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	expires, err := mpp.ParseExpires(first.Expires)
	require.NoError(t, err)
	now := expires.Add(time.Minute)
	method.now = func() time.Time { return now }
	ctx := paymentctx.WithOrigin(context.Background(), "https://api.example.com")

	late, err := method.CreateCredential(ctx, first)
	require.NoError(t, err)
	assert.Equal(t, first.ID, late.Challenge.ID)

	calls := zoneRPC.callCount()
	second := zoneTermsChallenge(t, now.Add(5*time.Minute), "second", nil)
	_, err = method.CreateCredential(ctx, second)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)
	require.ErrorIs(t, err, paymentctx.ErrSettlementPending)
	assert.Equal(t, first.ID, pending.ChallengeID)
	assert.Equal(t, late.Payload["senderTag"], pending.SenderTag)
	assert.Equal(t, []string{pending.SenderTag}, pending.SenderTags)
	assert.Contains(t, pending.Error(), pending.SenderTag)
	assert.Equal(t, calls, zoneRPC.callCount())

	again, err := method.CreateCredential(ctx, first)
	require.NoError(t, err)
	assert.Equal(t, late.Payload, again.Payload)
	assert.Len(t, zoneRPC.sent, 1)

	// The settled withdrawal remains ambiguous after the redemption window.
	now = expires.Add(zone.RedemptionGrace)
	_, err = method.CreateCredential(ctx, second)
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, first.ID, pending.ChallengeID)
	assert.Len(t, zoneRPC.sent, 1)
}

// A withdrawal another call is still waiting on is a payment in flight: a new
// challenge with the same terms withdraws for itself rather than share it.
func TestZoneWithdrawalWithWaiterIsNotResumedByOtherChallenge(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	withdrawal := method.pendingZoneWithdrawal(zoneWithdrawalKey(first))
	require.NotNil(t, withdrawal)
	method.zoneMu.Lock()
	assert.Zero(t, withdrawal.waiters)
	withdrawal.waiters++
	method.zoneMu.Unlock()

	second := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "second", nil)
	credential, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), second)
	require.NoError(t, err)
	assert.Equal(t, second.ID, credential.Challenge.ID)
	assert.Len(t, zoneRPC.sent, 2)
	assert.Same(t, withdrawal, method.pendingZoneWithdrawal(zoneWithdrawalKey(first)))
}

// An expired challenge with nothing outstanding for its terms is refused
// before anything is paid, on the Zone or on Tempo.
func TestZoneRefusesExpiredChallengeBeforePaying(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneTermsChallenge(t, time.Now().Add(-time.Second), "expired", nil)

	_, err := method.CreateCredential(context.Background(), challenge)
	require.ErrorIs(t, err, mpp.ErrorTypePaymentExpired)
	assert.Zero(t, zoneRPC.callCount())
	tempoRPC.mu.Lock()
	assert.Empty(t, tempoRPC.ranges)
	tempoRPC.mu.Unlock()
}

// Only an HTTP(S) origin counts as verified: an opaque origin such as "null"
// can't tell two servers apart, so a new challenge under it fails closed.
func TestZoneOpaqueOriginFailsClosed(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	for _, origin := range []string{"null", "file:///tmp/x", "ws://api.example.com"} {
		second := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "second-"+origin, nil)
		_, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), origin), second)
		var pending *ZoneSettlementPendingError
		require.ErrorAs(t, err, &pending, origin)
		assert.Equal(t, first.ID, pending.ChallengeID, origin)
	}
	assert.Len(t, zoneRPC.sent, 1)
}

func TestZoneOrigin(t *testing.T) {
	t.Parallel()
	for origin, want := range map[string]string{
		"":                            "",
		"null":                        "",
		"file:///tmp/x":               "",
		"ws://api.example.com":        "",
		"https://":                    "",
		"https://u@api.example.com":   "",
		"https://api.example.com/x":   "",
		"https://API.example.com:443": "https://api.example.com",
		"http://api.example.com:80":   "http://api.example.com",
		"http://localhost:8080":       "http://localhost:8080",
	} {
		assert.Equal(t, want, zoneOrigin(origin), origin)
	}
}

func TestZoneWithdrawalPastWindowReconcilesWithoutPayingAgain(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	expires, err := mpp.ParseExpires(first.Expires)
	require.NoError(t, err)
	now := expires.Add(zone.RedemptionGrace)
	method.now = func() time.Time { return now }
	ctx := paymentctx.WithOrigin(context.Background(), "https://api.example.com")
	credential, err := method.CreateCredential(ctx, first)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "settled, but its credential can no longer be redeemed")
	assert.Nil(t, credential)
	assert.Len(t, zoneRPC.sent, 1)
	// The settled withdrawal stays retained: a retry of its challenge fails
	// again without a network call, and a fresh challenge for its terms
	// fails closed instead of paying twice.
	assert.NotNil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(first)))
	calls := zoneRPC.callCount()
	_, err = method.CreateCredential(ctx, first)
	require.ErrorContains(t, err, "settled, but its credential can no longer be redeemed")
	assert.Equal(t, calls, zoneRPC.callCount())
	second := zoneTermsChallenge(t, now.Add(10*time.Minute), "second", nil)
	_, err = method.CreateCredential(ctx, second)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, first.ID, pending.ChallengeID)
	require.Len(t, pending.SenderTags, 1)
	assert.Equal(t, pending.SenderTags[0], pending.SenderTag)
	assert.Len(t, zoneRPC.sent, 1)
	// Once reconciled by hand, ResetZoneWithdrawal permits a new payment.
	hash, ok := method.ZoneWithdrawalTransactionHash(first)
	require.True(t, ok)
	assert.Equal(t, hash, pending.TransactionHash)
	require.NoError(t, method.ResetZoneWithdrawal(first, hash))
	credential, err = method.CreateCredential(ctx, second)
	require.NoError(t, err)
	assert.Equal(t, second.ID, credential.Challenge.ID)
	assert.Len(t, zoneRPC.sent, 2)
}

func TestZoneUnknownWithdrawalPastWindowKeepsTransactionHashAndReconciles(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "internal"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	first := zoneTermsChallenge(t, time.Now().Add(10*time.Minute), "first", nil)
	ctx := paymentctx.WithOrigin(context.Background(), "https://api.example.com")
	_, err := method.CreateCredential(ctx, first)
	var unknown *ZoneWithdrawalUnknownError
	require.ErrorAs(t, err, &unknown)
	hash := unknown.TransactionHash
	expires, err := mpp.ParseExpires(first.Expires)
	require.NoError(t, err)
	now := expires.Add(zone.RedemptionGrace)
	method.now = func() time.Time { return now }
	second := zoneTermsChallenge(t, now.Add(10*time.Minute), "second", nil)
	_, err = method.CreateCredential(ctx, second)
	require.ErrorAs(t, err, &unknown)
	assert.Equal(t, hash, unknown.TransactionHash)
	calls := zoneRPC.callCount()
	_, err = method.CreateCredential(ctx, first)
	require.ErrorAs(t, err, &unknown)
	assert.Equal(t, calls+1, zoneRPC.callCount())
	assert.Len(t, zoneRPC.sent, 1)
	zoneRPC.mode = "ok"
	credential, err := method.CreateCredential(ctx, first)
	require.ErrorContains(t, err, "settled, but its credential can no longer be redeemed")
	assert.Nil(t, credential)
	assert.NotNil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(first)))
	_, err = method.CreateCredential(ctx, second)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)
	assert.Equal(t, hash, pending.TransactionHash)
	assert.Len(t, zoneRPC.sent, 1)
}

func TestZonePrefersRedeemableWithdrawalOverExpiredUnresolvedMatch(t *testing.T) {
	t.Parallel()
	method, _, _, first := zonePendingFirst(t, "https://api.example.com")
	expires, err := mpp.ParseExpires(first.Expires)
	require.NoError(t, err)
	now := expires.Add(zone.RedemptionGrace)
	method.now = func() time.Time { return now }
	second := zoneTermsChallenge(t, now.Add(10*time.Minute), "second", nil)
	key := zoneWithdrawalKey(second)
	method.zoneWithdrawals[key] = &zoneWithdrawal{challenge: second, terms: zoneWithdrawalTerms(second, method.zone.id)}
	third := zoneTermsChallenge(t, now.Add(10*time.Minute), "third", nil)
	for range 100 {
		found, withdrawal, err := method.findZoneWithdrawal(third)
		require.NoError(t, err)
		assert.Equal(t, key, found)
		assert.Equal(t, second, withdrawal.challenge)
	}
}

func TestZoneExpiredReceiptReconciliationPublishesOutcomeSafely(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "internal"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	first := zoneTermsChallenge(t, time.Now().Add(10*time.Minute), "first", nil)
	ctx := paymentctx.WithOrigin(context.Background(), "https://api.example.com")
	_, err := method.CreateCredential(ctx, first)
	var unknown *ZoneWithdrawalUnknownError
	require.ErrorAs(t, err, &unknown)
	expires, err := mpp.ParseExpires(first.Expires)
	require.NoError(t, err)
	now := expires.Add(zone.RedemptionGrace)
	method.now = func() time.Time { return now }
	zoneRPC.mode = "ok"
	zoneRPC.looking = make(chan struct{}, 4)
	zoneRPC.release = make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = method.CreateCredential(ctx, first) })
	<-zoneRPC.looking
	described := *first
	described.Description = "same payment with different presentation"
	wg.Go(func() { _, _ = method.CreateCredential(ctx, &described) })
	fresh := zoneTermsChallenge(t, now.Add(10*time.Minute), "fresh", nil)
	wg.Go(func() {
		for range 1000 {
			_, _, _ = method.findZoneWithdrawal(fresh)
		}
	})
	close(zoneRPC.release)
	wg.Wait()
	assert.Len(t, zoneRPC.sent, 1)
}

type receiptPanicRPC struct {
	*zoneTestRPC
	panicReceipt bool
}

func (r *receiptPanicRPC) SendRequest(ctx context.Context, method string, params ...interface{}) (*temporpc.JSONRPCResponse, error) {
	if r.panicReceipt && method == "eth_getTransactionReceipt" {
		panic("receipt lookup failed")
	}
	return r.zoneTestRPC.SendRequest(ctx, method, params...)
}

func TestZoneReceiptPanicKeepsKnownWithdrawalRecoverable(t *testing.T) {
	t.Parallel()
	rpc := &zoneTestRPC{mode: "internal"}
	method, _ := newZoneMethod(t, rpc, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	_, err := method.CreateCredential(context.Background(), challenge)
	var unknown *ZoneWithdrawalUnknownError
	require.ErrorAs(t, err, &unknown)
	wrapper := &receiptPanicRPC{zoneTestRPC: rpc, panicReceipt: true}
	method.zone.rpc = wrapper
	require.Panics(t, func() { _, _ = method.CreateCredential(context.Background(), challenge) })
	wrapper.panicReceipt = false
	rpc.mode = "ok"
	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.NotNil(t, credential)
	assert.Len(t, rpc.sent, 1)
}

// A Zone RPC that redacts other contracts' logs leaves the outbox's
// WithdrawalRequested event out of the payer's receipt: the method derives the
// sender tag from the outbox's lastFallbackNonce at the withdrawal's block and
// the one before, and settles.
func TestZonePaysWhenZoneRPCRedactsOutboxEvents(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok", event: "none"}
	method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	credential, err := method.CreateCredential(context.Background(), zoneChallenge(t, nil))
	require.NoError(t, err)

	require.Len(t, zoneRPC.sent, 1)
	signer, err := temposigner.NewSigner(testPrivateKey)
	require.NoError(t, err)
	tag := zone.SenderTag(signer.Address(), crypto.Keccak256Hash(common.FromHex(zoneRPC.sent[0])), 1).Hex()
	assert.Equal(t, tag, credential.Payload["senderTag"])
	assert.Equal(t, zoneTestSettlement, credential.Payload["hash"])
	assert.Equal(t, tag, tempoRPC.topics[2])
}

// A sender tag read that fails after the withdrawal was sent fails the call
// without withdrawing again: a retry of the challenge derives the tag again
// and settles the one withdrawal.
func TestZoneRetriesFailedSenderTagReadWithoutWithdrawingAgain(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok", event: "none", failNonceReads: true}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)

	_, err := method.CreateCredential(context.Background(), challenge)
	require.ErrorContains(t, err, "sender tag could not be read")
	var unknown *ZoneWithdrawalUnknownError
	assert.NotErrorAs(t, err, &unknown)
	require.Len(t, zoneRPC.sent, 1)
	assert.Contains(t, err.Error(), crypto.Keccak256Hash(common.FromHex(zoneRPC.sent[0])).Hex())

	zoneRPC.mu.Lock()
	zoneRPC.failNonceReads = false
	zoneRPC.mu.Unlock()
	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Equal(t, "zone", credential.Payload["type"])
	assert.Len(t, zoneRPC.sent, 1)
}

// Candidate sender tags derived once are kept for the withdrawal, so a retry
// after the settlement wait gave up does not read the Zone's state at the
// withdrawal's block again, which a node that prunes old state may no longer
// hold.
func TestZoneKeepsDerivedSenderTagsForRetries(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok", event: "none"}
	method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.Zone.SettlementTimeout = time.Nanosecond })
	tempoRPC.settled = false
	challenge := zoneChallenge(t, nil)

	_, err := method.CreateCredential(context.Background(), challenge)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)

	zoneRPC.mu.Lock()
	zoneRPC.failNonceReads = true
	zoneRPC.mu.Unlock()
	tempoRPC.settled = true
	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Equal(t, pending.SenderTag, credential.Payload["senderTag"])
	assert.Len(t, zoneRPC.sent, 1)
}

// A withdrawal whose tag the Zone RPC hid in a block that added several
// withdrawals waits for any of the candidate tags, and a settlement wait that
// gives up reports them all, with no single SenderTag.
func TestZoneSettlementPendingErrorCarriesSenderTags(t *testing.T) {
	t.Parallel()
	signer, err := temposigner.NewSigner(testPrivateKey)
	require.NoError(t, err)

	t.Run("known", func(t *testing.T) {
		t.Parallel()
		zoneRPC := &zoneTestRPC{mode: "ok"}
		method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.Zone.SettlementTimeout = time.Nanosecond })
		tempoRPC.settled = false
		_, err := method.CreateCredential(context.Background(), zoneChallenge(t, nil))
		var pending *ZoneSettlementPendingError
		require.ErrorAs(t, err, &pending)
		tag := zone.SenderTag(signer.Address(), crypto.Keccak256Hash(common.FromHex(zoneRPC.sent[0])), 1).Hex()
		assert.Equal(t, []string{tag}, pending.SenderTags)
		assert.Equal(t, tag, pending.SenderTag)
		assert.Contains(t, pending.Error(), "withdrawal "+tag+" for challenge")
	})

	t.Run("candidates", func(t *testing.T) {
		t.Parallel()
		zoneRPC := &zoneTestRPC{mode: "ok", event: "none", lastFallbackNonce: 2}
		method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.Zone.SettlementTimeout = time.Nanosecond })
		tempoRPC.settled = false
		_, err := method.CreateCredential(context.Background(), zoneChallenge(t, nil))
		var pending *ZoneSettlementPendingError
		require.ErrorAs(t, err, &pending)
		txHash := crypto.Keccak256Hash(common.FromHex(zoneRPC.sent[0]))
		tags := []string{zone.SenderTag(signer.Address(), txHash, 1).Hex(), zone.SenderTag(signer.Address(), txHash, 2).Hex()}
		assert.Equal(t, tags, pending.SenderTags)
		assert.Empty(t, pending.SenderTag)
		assert.Contains(t, pending.Error(), "withdrawal with sender tag "+tags[0]+" or "+tags[1]+" for challenge")
		// The settlement filter asks for either tag.
		assert.Equal(t, tags, tempoRPC.topics[2])
	})
}

// A retry of a withdrawal whose receipt hid its tag looks the receipt up
// again, so a receipt that now carries the WithdrawalRequested event gives
// the tag even while the outbox reads fail.
func TestZoneRetryReadsRedactedReceiptAgain(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok", event: "none", failNonceReads: true}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)

	_, err := method.CreateCredential(context.Background(), challenge)
	require.ErrorContains(t, err, "sender tag could not be read")
	zoneRPC.mu.Lock()
	zoneRPC.event = ""
	receipts := zoneRPC.receipts
	zoneRPC.mu.Unlock()

	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	signer, err := temposigner.NewSigner(testPrivateKey)
	require.NoError(t, err)
	tag := zone.SenderTag(signer.Address(), crypto.Keccak256Hash(common.FromHex(zoneRPC.sent[0])), 1).Hex()
	assert.Equal(t, tag, credential.Payload["senderTag"])
	assert.Greater(t, zoneRPC.receipts, receipts)
	assert.Len(t, zoneRPC.sent, 1)
}

// Outbox nonces that name no candidate tag give the same answer on every
// read: the call says so rather than asking for a retry, and the withdrawal
// stays pending, so the challenge is never paid twice.
func TestZoneReportsUnresolvableSenderTag(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok", event: "none", lastFallbackNonce: 65}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)

	for range 2 {
		_, err := method.CreateCredential(context.Background(), challenge)
		require.ErrorIs(t, err, zone.ErrSenderTagsUnresolved)
		require.ErrorIs(t, err, paymentctx.ErrFundsMoved)
		assert.ErrorContains(t, err, "the Zone outbox does not identify its sender tag")
		assert.NotContains(t, err.Error(), "retry the challenge")
		assert.NotErrorIs(t, err, paymentctx.ErrSettlementPending)
	}
	assert.Len(t, zoneRPC.sent, 1)
}

// The outbox reads that derive candidate tags are bounded, so a stalled Zone
// RPC does not hold the paid request until the caller's context ends.
func TestZoneBoundsSenderTagReads(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok", event: "none", hangNonceReads: true}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	method.zoneSenderTagReadTimeout = 50 * time.Millisecond

	_, err := method.CreateCredential(context.Background(), zoneChallenge(t, nil))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "sender tag could not be read")
	assert.Len(t, zoneRPC.sent, 1)
}

// Candidate tags are derived again on a retry; when they change, the
// settlement search starts again from its first block, since the blocks it
// checkpointed were searched for other tags.
func TestZoneSearchesAgainWhenCandidateSenderTagsChange(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok", event: "none"}
	method, tempoRPC := newZoneMethod(t, zoneRPC, zoneTestChainID, func(c *Config) { c.Zone.SettlementTimeout = time.Nanosecond })
	tempoRPC.settled = false
	challenge := zoneChallenge(t, nil)

	_, err := method.CreateCredential(context.Background(), challenge)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)
	require.Len(t, pending.SenderTags, 1)

	// Say the first search checkpointed past the block that settles it.
	method.zoneMu.Lock()
	require.Len(t, method.zoneWithdrawals, 1)
	var from uint64
	for _, withdrawal := range method.zoneWithdrawals {
		from = *withdrawal.settlementFrom
		checkpoint := from + 5
		withdrawal.settlementStart = &checkpoint
	}
	method.zoneMu.Unlock()
	zoneRPC.mu.Lock()
	zoneRPC.lastFallbackNonce = 2
	zoneRPC.mu.Unlock()
	tempoRPC.mu.Lock()
	tempoRPC.settled, tempoRPC.settledAt, tempoRPC.ranges = true, from+2, nil
	tempoRPC.mu.Unlock()

	credential, err := method.CreateCredential(context.Background(), challenge)
	require.NoError(t, err)
	assert.Equal(t, zoneTestSettlement, credential.Payload["hash"])
	tempoRPC.mu.Lock()
	defer tempoRPC.mu.Unlock()
	assert.Equal(t, from, tempoRPC.ranges[0][0])
	assert.Len(t, zoneRPC.sent, 1)
}

func TestZoneSettlementPendingErrorWithSingleSenderTag(t *testing.T) {
	t.Parallel()
	err := &ZoneSettlementPendingError{ChallengeID: "id", SenderTag: "0x01", ZoneID: 3}
	assert.Contains(t, err.Error(), "Zone 3 withdrawal 0x01 for challenge")
}

func TestZoneExpiredWithdrawalDoesNotExposeSenderTagToOtherOrigin(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	expires, err := mpp.ParseExpires(first.Expires)
	require.NoError(t, err)
	now := expires.Add(zone.RedemptionGrace)
	method.now = func() time.Time { return now }
	second := zoneTermsChallenge(t, now.Add(5*time.Minute), "second", nil)
	calls := zoneRPC.callCount()
	for _, origin := range []string{"", "https://other.example.com"} {
		_, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), origin), second)
		var pending *ZoneSettlementPendingError
		require.ErrorAs(t, err, &pending)
		assert.Empty(t, pending.SenderTag)
		assert.Empty(t, pending.TransactionHash)
	}
	assert.Equal(t, calls, zoneRPC.callCount())
	assert.Len(t, zoneRPC.sent, 1)
}

func TestResetZoneWithdrawal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		hash      string
		finished  bool
		waiters   int
		wantError bool
	}{
		{"reconciled", "original", true, 0, false},
		{"stale attempt", "different", true, 0, true},
		{"missing hash", "", true, 0, true},
		{"sending", "original", false, 0, true},
		{"waiting for settlement", "original", true, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			challenge := zoneTermsChallenge(t, time.Now().Add(-time.Hour), "retained", nil)
			key := zoneWithdrawalKey(challenge)
			done := make(chan struct{})
			if tc.finished {
				close(done)
			}
			withdrawal := &zoneWithdrawal{challenge: challenge, hash: "original", sent: true, done: done, waiters: tc.waiters}
			method := &Method{zoneWithdrawals: map[string]*zoneWithdrawal{key: withdrawal}}
			err := method.ResetZoneWithdrawal(challenge, tc.hash)
			if tc.wantError {
				require.Error(t, err)
				assert.Same(t, withdrawal, method.pendingZoneWithdrawal(key))
			} else {
				require.NoError(t, err)
				assert.Nil(t, method.pendingZoneWithdrawal(key))
				require.NoError(t, method.ResetZoneWithdrawal(challenge, tc.hash))
			}
		})
	}
}

func TestResetZoneWithdrawalRequiresChallenge(t *testing.T) {
	t.Parallel()
	var method Method
	require.Error(t, method.ResetZoneWithdrawal(nil, "original"))
}

func TestResetZoneWithdrawalAllowsNewPaymentAfterManualReconciliation(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "https://api.example.com")
	hash, ok := method.ZoneWithdrawalTransactionHash(first)
	require.True(t, ok)
	require.NotEmpty(t, hash)
	require.NoError(t, method.ResetZoneWithdrawal(first, hash))
	second := zoneTermsChallenge(t, time.Now().Add(6*time.Minute), "after-reconciliation", nil)
	_, _ = method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), second)
	assert.Len(t, zoneRPC.sent, 2)
}

func TestZoneOriginlessLateSuccessCanBeManuallyReset(t *testing.T) {
	t.Parallel()
	method, zoneRPC, _, first := zonePendingFirst(t, "")
	expires, err := mpp.ParseExpires(first.Expires)
	require.NoError(t, err)
	now := expires.Add(time.Minute)
	method.now = func() time.Time { return now }
	_, err = method.CreateCredential(context.Background(), first)
	require.NoError(t, err)
	now = expires.Add(zone.RedemptionGrace)
	second := zoneTermsChallenge(t, now.Add(5*time.Minute), "replacement", nil)
	_, err = method.CreateCredential(context.Background(), second)
	var pending *ZoneSettlementPendingError
	require.ErrorAs(t, err, &pending)
	assert.Empty(t, pending.TransactionHash)
	_, ok := method.ZoneWithdrawalTransactionHash(second)
	assert.False(t, ok)
	hash, ok := method.ZoneWithdrawalTransactionHash(first)
	require.True(t, ok)
	require.NotEmpty(t, hash)
	require.NoError(t, method.ResetZoneWithdrawal(first, hash))
	_, err = method.CreateCredential(context.Background(), second)
	require.NoError(t, err)
	assert.Len(t, zoneRPC.sent, 2)
	_, ok = method.ZoneWithdrawalTransactionHash(nil)
	assert.False(t, ok)
}

func TestZonePanicRetainsOnlyBroadcastReadyWithdrawals(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"nonce", "send", "receipt"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			rpc := &zoneTestRPC{mode: "ok"}
			fail := func() { panic("RPC panic") }
			switch stage {
			case "nonce":
				rpc.onNonce = fail
			case "send":
				rpc.onSend = fail
			default:
				rpc.onReceipt = fail
			}
			method, _ := newZoneMethod(t, rpc, zoneTestChainID, nil)
			challenge := zoneChallenge(t, nil)
			require.Panics(t, func() { _, _ = method.CreateCredential(context.Background(), challenge) })
			hash, retained := method.ZoneWithdrawalTransactionHash(challenge)
			assert.Equal(t, stage != "nonce", retained)
			if retained {
				assert.NotEmpty(t, hash)
			}
			rpc.onNonce, rpc.onReceipt, rpc.onSend = nil, nil, nil
			_, err := method.CreateCredential(context.Background(), challenge)
			require.NoError(t, err)
			assert.Len(t, rpc.sent, 1)
		})
	}
}

func TestZoneSharedPendingErrorKeepsOriginRedaction(t *testing.T) {
	t.Parallel()
	for _, origin := range []string{"https://api.example.com", "https://other.example.com", ""} {
		t.Run(origin, func(t *testing.T) {
			t.Parallel()
			method, zoneRPC, tempoRPC, first := zonePendingFirst(t, "https://api.example.com")
			tempoRPC.mu.Lock()
			tempoRPC.settled = false
			tempoRPC.mu.Unlock()
			expires, err := mpp.ParseExpires(first.Expires)
			require.NoError(t, err)
			method.now = func() time.Time { return expires.Add(zone.RedemptionGrace) }
			calls := zoneRPC.callCount()
			leader := make(chan error, 1)
			follower := make(chan error, 1)
			method.zoneMu.Lock()
			go func() {
				_, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), "https://api.example.com"), first)
				leader <- err
			}()
			require.Eventually(t, func() bool {
				method.signingMu.Lock()
				defer method.signingMu.Unlock()
				return len(method.signing) == 1
			}, time.Second, time.Millisecond)
			go func() {
				_, err := method.CreateCredential(paymentctx.WithOrigin(context.Background(), origin), first)
				follower <- err
			}()
			waitForSigningWaiters(t, method, 1)
			method.zoneMu.Unlock()
			var original, shared *ZoneSettlementPendingError
			require.ErrorAs(t, <-leader, &original)
			require.ErrorAs(t, <-follower, &shared)
			require.NotEmpty(t, original.TransactionHash)
			if origin == "https://api.example.com" {
				assert.Equal(t, original.TransactionHash, shared.TransactionHash)
			} else {
				assert.Empty(t, shared.TransactionHash)
				assert.Empty(t, shared.SenderTag)
				assert.Empty(t, shared.SenderTags)
			}
			assert.Equal(t, calls, zoneRPC.callCount())
			assert.Len(t, zoneRPC.sent, 1)
		})
	}
}

// AddsFee reports a challenge the method pays from its Zone, whose
// withdrawal fee adds to the amount, without any RPC call, and not one it
// pays on Tempo.
func TestZoneAddsFee(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	assert.True(t, method.AddsFee(paymentctx.Marker{}, zoneChallenge(t, nil)))
	assert.True(t, method.AddsFee(paymentctx.Marker{}, zoneChallenge(t, func(p *tempo.ChargeRequestParams) { p.ChainID = 0 })))
	assert.False(t, method.AddsFee(paymentctx.Marker{}, zoneChallenge(t, func(p *tempo.ChargeRequestParams) { p.Zones = nil })))

	plain, err := New(Config{PrivateKey: testPrivateKey, RPC: &zoneTestTempoRPC{}, PaymentPolicy: allowAll})
	require.NoError(t, err)
	assert.False(t, plain.AddsFee(paymentctx.Marker{}, zoneChallenge(t, nil)))
	assert.Zero(t, zoneRPC.callCount())
}

// The client's spending approval runs with the withdrawal fee read just
// before the withdrawal is sent; a refusal sends nothing.
func TestZoneSpendingApprovalGetsWithdrawalFee(t *testing.T) {
	t.Parallel()
	zoneRPC := &zoneTestRPC{mode: "ok"}
	method, _ := newZoneMethod(t, zoneRPC, zoneTestChainID, nil)
	challenge := zoneChallenge(t, nil)
	refused := errors.New("refused")
	var got *big.Int
	ctx := paymentctx.WithAuthorize(context.Background(), func(_ context.Context, fee *big.Int) error {
		got = fee
		return refused
	})
	_, err := method.CreateCredential(ctx, challenge)
	require.ErrorIs(t, err, refused)
	require.NotNil(t, got)
	assert.Equal(t, int64(zoneTestFee), got.Int64())
	assert.Empty(t, zoneRPC.sent)
	assert.Nil(t, method.pendingZoneWithdrawal(zoneWithdrawalKey(challenge)))

	ctx = paymentctx.WithAuthorize(context.Background(), func(context.Context, *big.Int) error { return nil })
	_, err = method.CreateCredential(ctx, challenge)
	require.NoError(t, err)
	assert.Len(t, zoneRPC.sent, 1)
}
