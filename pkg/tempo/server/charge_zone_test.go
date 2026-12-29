package chargeserver

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	"github.com/tempoxyz/mpp-go/pkg/tempo/internal/zone"
)

const (
	zoneTestMerchant      = "0x2222222222222222222222222222222222222222"
	zoneTestOther         = "0x3333333333333333333333333333333333333333"
	zoneTestOtherCurrency = "0x20c0000000000000000000000000000000000002"
	zoneTestID            = uint32(3)
)

var (
	zoneSettlementHash = "0x" + strings.Repeat("ab", 32)
	zoneTagA           = "0x" + strings.Repeat("a1", 32)
	zoneTagB           = "0x" + strings.Repeat("b2", 32)
)

// zoneWithdrawalFixture is one withdrawal the mock settlement transaction
// processes; zero fields take the charge's values.
type zoneWithdrawalFixture struct {
	senderTag      string
	memo           string
	to             string
	token          string
	amount         *big.Int
	gasLimit       uint64
	callbackFailed bool
	eventPortal    *common.Address
	notInCalldata  bool
}

// zoneRPC serves a Tempo settlement transaction of Zone 3's portal that
// processes the fixture withdrawals.
type zoneRPC struct {
	withdrawals []zoneWithdrawalFixture
	reverted    bool
	methods     []string
	// rpcError, when set, has method answer with a JSON-RPC error carrying
	// this message.
	rpcError map[string]string
	// transfers adds the portal's TIP-20 Transfer of each withdrawal to the
	// receipt; onlyTransfers leaves out its WithdrawalProcessed events.
	transfers     bool
	onlyTransfers bool
	// settledAt is the timestamp of the settlement's block (now when zero).
	settledAt time.Time
}

func (r *zoneRPC) GetChainID(context.Context) (uint64, error) { return 42431, nil }

func (r *zoneRPC) GetTransactionCount(context.Context, string) (uint64, error) { return 0, nil }

func (r *zoneRPC) SendRawTransaction(context.Context, string) (string, error) {
	return "", fmt.Errorf("unexpected send")
}

func (r *zoneRPC) SendRequest(_ context.Context, method string, _ ...interface{}) (*temporpc.JSONRPCResponse, error) {
	r.methods = append(r.methods, method)
	if message, ok := r.rpcError[method]; ok {
		return &temporpc.JSONRPCResponse{Error: &temporpc.JSONRPCError{Code: -32000, Message: message}}, nil
	}
	portal := zone.PortalAddress(zoneTestID)
	switch method {
	case "eth_getBlockByNumber":
		settledAt := r.settledAt
		if settledAt.IsZero() {
			settledAt = time.Now()
		}
		return &temporpc.JSONRPCResponse{Result: map[string]any{"number": "0x10", "timestamp": hexutil.EncodeUint64(uint64(settledAt.Unix()))}}, nil
	case "eth_getTransactionReceipt":
		logs := make([]any, 0, len(r.withdrawals))
		for _, w := range r.withdrawals {
			if r.transfers {
				logs = append(logs, zoneTransferLogs(portal, common.HexToAddress(w.toOr(zoneTestMerchant)), w.amountOr(), w.memo)...)
			}
			if r.onlyTransfers {
				continue
			}
			address := portal
			if w.eventPortal != nil {
				address = *w.eventPortal
			}
			data, err := zone.PortalABI.Events["WithdrawalProcessed"].Inputs.NonIndexed().Pack(
				common.HexToAddress(w.tokenOr(testCurrency)), w.amountOr(), !w.callbackFailed)
			if err != nil {
				return nil, err
			}
			logs = append(logs, map[string]any{
				"address": address.Hex(),
				"topics": []any{
					zone.ProcessedTopic.Hex(),
					common.BytesToHash(common.HexToAddress(w.toOr(zoneTestMerchant)).Bytes()).Hex(),
					w.senderTag,
				},
				"data": hexutil.Encode(data),
			})
		}
		status := "0x1"
		if r.reverted {
			status = "0x0"
		}
		return &temporpc.JSONRPCResponse{Result: map[string]any{
			"transactionHash": zoneSettlementHash,
			"blockNumber":     "0x10",
			"status":          status,
			"logs":            logs,
		}}, nil
	case "eth_getTransactionByHash":
		withdrawals := make([]zone.Withdrawal, 0, len(r.withdrawals))
		for _, w := range r.withdrawals {
			if w.notInCalldata {
				continue
			}
			withdrawals = append(withdrawals, zone.Withdrawal{
				Token:           common.HexToAddress(w.tokenOr(testCurrency)),
				SenderTag:       common.HexToHash(w.senderTag),
				To:              common.HexToAddress(w.toOr(zoneTestMerchant)),
				Amount:          w.amountOr(),
				Memo:            common.HexToHash(w.memo),
				GasLimit:        w.gasLimit,
				FallbackNonce:   1,
				CallbackData:    []byte{},
				EncryptedSender: []byte{},
			})
		}
		data, err := zone.PortalABI.Pack("processWithdrawals", withdrawals, [32]byte{})
		if err != nil {
			return nil, err
		}
		return &temporpc.JSONRPCResponse{Result: map[string]any{
			"hash":  zoneSettlementHash,
			"from":  "0x4444444444444444444444444444444444444444",
			"type":  "0x76",
			"calls": []any{map[string]any{"to": portal.Hex(), "data": hexutil.Encode(data)}},
		}}, nil
	}
	return nil, fmt.Errorf("unexpected %s", method)
}

func (w zoneWithdrawalFixture) tokenOr(fallback string) string {
	if w.token != "" {
		return w.token
	}
	return fallback
}

func (w zoneWithdrawalFixture) toOr(fallback string) string {
	if w.to != "" {
		return w.to
	}
	return fallback
}

func (w zoneWithdrawalFixture) amountOr() *big.Int {
	if w.amount != nil {
		return w.amount
	}
	return big.NewInt(1_000_000)
}

type zoneSetup struct {
	rpc    *zoneRPC
	method *Method
}

func newZoneSetup(t *testing.T, zones *tempo.Zones) zoneSetup {
	t.Helper()
	if zones == nil {
		zones = &tempo.Zones{IDs: []uint32{zoneTestID}}
	}
	rpc := &zoneRPC{}
	method, err := New(Config{
		RPC:        rpc,
		Store:      tempo.NewMemoryStore(),
		Currencies: []string{testCurrency},
		Recipient:  zoneTestMerchant,
		ChainID:    tempo.ChainIDModerato,
		Zones:      zones,
	})
	require.NoError(t, err)
	return zoneSetup{rpc: rpc, method: method}
}

// challenge issues a challenge for 1 unit, and returns its attribution memo.
func (s zoneSetup) challenge(t *testing.T, params server.ChargeParams) (*mpp.Challenge, string) {
	t.Helper()
	params.Amount = "1"
	request, err := s.method.BuildChargeRequest(params)
	require.NoError(t, err)
	challenge := nonceChallenge("secret-key", testRealm, tempo.MethodName, tempo.IntentCharge, request,
		mpp.WithExpires(mpp.ExpiresIn(5*time.Minute)))
	return challenge, tempo.EncodeAttribution(challenge.Realm, "", challenge.ID)
}

func (s zoneSetup) verify(challenge *mpp.Challenge, senderTag string, zoneID uint32) (*mpp.Receipt, error) {
	credential := &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload: map[string]any{
			"type":      "zone",
			"hash":      zoneSettlementHash,
			"senderTag": senderTag,
			"zoneId":    int64(zoneID),
		},
	}
	return s.method.intent.Verify(context.Background(), credential, challenge.Request)
}

func TestZoneAdvertisesAcceptedZones(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, &tempo.Zones{IDs: []uint32{3, 7}})
	challenge, _ := s.challenge(t, server.ChargeParams{})
	assert.Equal(t, []uint32{3, 7}, challenge.Request["methodDetails"].(map[string]any)["zones"])

	s = newZoneSetup(t, &tempo.Zones{Any: true})
	challenge, _ = s.challenge(t, server.ChargeParams{})
	assert.Equal(t, true, challenge.Request["methodDetails"].(map[string]any)["zones"])

	// A route overrides the method's Zones.
	challenge, _ = s.challenge(t, server.ChargeParams{Zones: &tempo.Zones{IDs: []uint32{9}}})
	assert.Equal(t, []uint32{9}, challenge.Request["methodDetails"].(map[string]any)["zones"])
}

func TestZoneAcceptsSettledWithdrawal(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, memo := s.challenge(t, server.ChargeParams{})
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
	receipt, err := s.verify(challenge, zoneTagA, zoneTestID)
	require.NoError(t, err)
	assert.Equal(t, tempo.MethodName, receipt.Method)
	assert.Equal(t, zoneSettlementHash, receipt.Reference)
	assert.Equal(t, "success", receipt.Status)
	assert.True(t, strings.EqualFold(testCurrency, receipt.FundingCurrency), receipt.FundingCurrency)

	validation, err := s.method.intent.(*Intent).Validate(context.Background(), &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload:   tempo.ChargeCredentialPayload{Type: tempo.CredentialTypeZone, Hash: zoneSettlementHash, SenderTag: zoneTagA, ZoneID: zoneTestID}.Map(),
	}, challenge.Request)
	require.NoError(t, err)
	assert.Equal(t, "push", validation.Details["mode"])
}

// Nothing binds a zone credential's source to the withdrawal, so the server
// reports no payer for it, as mppx does.
func TestZoneRejectsCredentialWithSource(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, memo := s.challenge(t, server.ChargeParams{})
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
	credential := &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload:   tempo.ChargeCredentialPayload{Type: tempo.CredentialTypeZone, Hash: zoneSettlementHash, SenderTag: zoneTagA, ZoneID: zoneTestID}.Map(),
		Source:    fmt.Sprintf("did:pkh:eip155:%d:%s", tempo.ChainIDModerato, zoneTestOther),
	}
	_, err := s.method.intent.(*Intent).Validate(context.Background(), credential, challenge.Request)
	assert.ErrorContains(t, err, "zone credentials must not carry a source")
	_, err = s.method.intent.Verify(context.Background(), credential, challenge.Request)
	assert.ErrorContains(t, err, "zone credentials must not carry a source")
	assert.NotContains(t, s.rpc.methods, "eth_getTransactionReceipt")
}

func TestZoneRejectsCredentialWithoutSettlementHash(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, _ := s.challenge(t, server.ChargeParams{})
	_, err := s.method.intent.Verify(context.Background(), &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload:   map[string]any{"type": "zone", "senderTag": zoneTagA, "zoneId": int64(zoneTestID)},
	}, challenge.Request)
	require.Error(t, err)
	assert.NotContains(t, s.rpc.methods, "eth_getTransactionReceipt")
}

func TestZoneRejectsReplayedWithdrawal(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, memo := s.challenge(t, server.ChargeParams{})
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
	_, err := s.verify(challenge, zoneTagA, zoneTestID)
	require.NoError(t, err)
	_, err = s.verify(challenge, zoneTagA, zoneTestID)
	assert.ErrorContains(t, err, "zone withdrawal has already been used")
}

func TestZoneAcceptsTwoPaymentsSettledInOneTransaction(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	a, memoA := s.challenge(t, server.ChargeParams{})
	b, memoB := s.challenge(t, server.ChargeParams{ExternalID: "b"})
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memoA}, {senderTag: zoneTagB, memo: memoB}}
	_, err := s.verify(a, zoneTagA, zoneTestID)
	require.NoError(t, err)
	_, err = s.verify(b, zoneTagB, zoneTestID)
	require.NoError(t, err)
}

func TestZoneRejectsWithdrawalBoundToAnotherChallenge(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	_, memoA := s.challenge(t, server.ChargeParams{})
	b, _ := s.challenge(t, server.ChargeParams{ExternalID: "b"})
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memoA}}
	_, err := s.verify(b, zoneTagA, zoneTestID)
	assert.ErrorContains(t, err, "memo is not bound to this challenge")
	assert.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
}

func TestZoneRejectsWithdrawalWithoutMPPMemo(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, _ := s.challenge(t, server.ChargeParams{})
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: "0x" + strings.Repeat("00", 32)}}
	_, err := s.verify(challenge, zoneTagA, zoneTestID)
	assert.ErrorContains(t, err, "memo is not bound to this challenge")
	assert.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
}

func TestZoneRejectsMismatchedWithdrawal(t *testing.T) {
	t.Parallel()
	otherPortal := zone.PortalAddress(4)
	for name, tc := range map[string]struct {
		fixture zoneWithdrawalFixture
		want    string
	}{
		"recipient":                        {zoneWithdrawalFixture{to: zoneTestOther}, "zone withdrawal not found"},
		"amount":                           {zoneWithdrawalFixture{amount: big.NewInt(999_999)}, "zone withdrawal not found"},
		"currency":                         {zoneWithdrawalFixture{token: zoneTestOtherCurrency}, "zone withdrawal not found"},
		"bounced withdrawal":               {zoneWithdrawalFixture{callbackFailed: true}, "zone withdrawal bounced"},
		"event from another portal":        {zoneWithdrawalFixture{eventPortal: &otherPortal}, "not settled"},
		"withdrawal missing from calldata": {zoneWithdrawalFixture{notInCalldata: true}, "zone withdrawal not found"},
		"callback withdrawal":              {zoneWithdrawalFixture{gasLimit: 100_000}, "zone withdrawal not found"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newZoneSetup(t, nil)
			challenge, memo := s.challenge(t, server.ChargeParams{})
			fixture := tc.fixture
			fixture.senderTag, fixture.memo = zoneTagA, memo
			s.rpc.withdrawals = []zoneWithdrawalFixture{fixture}
			_, err := s.verify(challenge, zoneTagA, zoneTestID)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestZoneRejectsRevertedSettlement(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, memo := s.challenge(t, server.ChargeParams{})
	s.rpc.reverted = true
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
	_, err := s.verify(challenge, zoneTagA, zoneTestID)
	assert.ErrorIs(t, err, mpp.ErrorTypeVerificationFailed)
	assert.ErrorContains(t, err, "settlement transaction reverted")
}

func TestZoneRejectsZoneTheChallengeDoesNotAccept(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, _ := s.challenge(t, server.ChargeParams{})
	_, err := s.verify(challenge, zoneTagA, 4)
	assert.ErrorContains(t, err, "zone is not accepted for this challenge")
	assert.NotContains(t, s.rpc.methods, "eth_getTransactionReceipt")
}

func TestZoneAcceptsAnyZone(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, &tempo.Zones{Any: true})
	challenge, memo := s.challenge(t, server.ChargeParams{})
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
	_, err := s.verify(challenge, zoneTagA, zoneTestID)
	require.NoError(t, err)
}

func TestZoneChecksPortalOfNamedZoneWhenAnyZoneIsAccepted(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, &tempo.Zones{Any: true})
	challenge, memo := s.challenge(t, server.ChargeParams{})
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
	// The settlement came from Zone 3's portal, not Zone 4's.
	_, err := s.verify(challenge, zoneTagA, 4)
	assert.ErrorContains(t, err, "zone withdrawal not settled")
}

func TestZoneRejectsInvalidZoneID(t *testing.T) {
	t.Parallel()
	// 421700003 is a Zone chain ID, not a Zone ID: it must not reach Zone 3's portal.
	for _, zoneID := range []any{int64(0), int64(-1), 1.5, int64(1 << 32), int64(421_700_000), int64(421_700_003)} {
		s := newZoneSetup(t, &tempo.Zones{Any: true})
		challenge, _ := s.challenge(t, server.ChargeParams{})
		_, err := s.method.intent.Verify(context.Background(), &mpp.Credential{
			Challenge: challenge.ToEcho(),
			Payload:   map[string]any{"type": "zone", "hash": zoneSettlementHash, "senderTag": zoneTagA, "zoneId": zoneID},
		}, challenge.Request)
		assert.Error(t, err, "zone ID %v", zoneID)
		assert.NotContains(t, s.rpc.methods, "eth_getTransactionReceipt")
	}
}

func TestZoneRejectsPullOnlyChallenge(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, _ := s.challenge(t, server.ChargeParams{SupportedModes: []tempo.ChargeMode{tempo.ChargeModePull}})
	_, err := s.verify(challenge, zoneTagA, zoneTestID)
	assert.ErrorContains(t, err, "zone credentials are not supported for this challenge")
	assert.NotContains(t, s.rpc.methods, "eth_getTransactionReceipt")
}

func TestZoneRejectsSplitPayments(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, _ := s.challenge(t, server.ChargeParams{Splits: []tempo.SplitParams{{Amount: "0.1", Recipient: zoneTestOther}}})
	_, err := s.verify(challenge, zoneTagA, zoneTestID)
	assert.ErrorContains(t, err, "zone credentials do not support split payments")
}

// A Zone settlement transaction can't also be redeemed as a hash credential,
// which would pay twice for a withdrawal its zone credential pays; zone
// credentials for the batch it settles still verify.
func TestZoneSettlementRejectedAsHashCredential(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	a, memoA := s.challenge(t, server.ChargeParams{})
	b, memoB := s.challenge(t, server.ChargeParams{ExternalID: "b"})
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memoA}, {senderTag: zoneTagB, memo: memoB}}

	hashCredential := &mpp.Credential{
		Challenge: a.ToEcho(),
		Payload:   map[string]any{"type": "hash", "hash": zoneSettlementHash},
		Source:    fmt.Sprintf("did:pkh:eip155:%d:%s", tempo.ChainIDModerato, zoneTestOther),
	}
	_, err := s.method.intent.Verify(context.Background(), hashCredential, a.Request)
	var paymentErr *mpp.PaymentError
	require.ErrorAs(t, err, &paymentErr)
	assert.Equal(t, mpp.ErrorTypeVerificationFailed, paymentErr.Type)
	assert.ErrorContains(t, err, "zone settlement transactions can't be redeemed as hash credentials; use a zone credential")
	assert.Contains(t, s.rpc.methods, "eth_getTransactionReceipt")

	_, err = s.verify(a, zoneTagA, zoneTestID)
	require.NoError(t, err)
	_, err = s.verify(b, zoneTagB, zoneTestID)
	require.NoError(t, err)
}

// An upstream node's JSON-RPC error text never reaches the client's problem
// response.
func TestZoneHidesUpstreamRPCErrors(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"eth_getTransactionReceipt", "eth_getTransactionByHash"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			s := newZoneSetup(t, nil)
			challenge, memo := s.challenge(t, server.ChargeParams{})
			s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
			s.rpc.rpcError = map[string]string{method: "upstream secret: node-7.internal"}
			_, err := s.verify(challenge, zoneTagA, zoneTestID)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "node-7.internal")
			var paymentErr *mpp.PaymentError
			require.ErrorAs(t, err, &paymentErr)
			assert.NotContains(t, paymentErr.Detail, "node-7.internal")
		})
	}
}

func newZoneGraceSetup(t *testing.T, grace time.Duration) zoneSetup {
	t.Helper()
	rpc := &zoneRPC{}
	method, err := New(Config{
		RPC:             rpc,
		Store:           tempo.NewMemoryStore(),
		Currencies:      []string{testCurrency},
		Recipient:       zoneTestMerchant,
		ChainID:         tempo.ChainIDModerato,
		Zones:           &tempo.Zones{IDs: []uint32{zoneTestID}},
		CredentialGrace: grace,
	})
	require.NoError(t, err)
	return zoneSetup{rpc: rpc, method: method}
}

// expiredChallenge issues a challenge for 1 unit that expired ago, carrying
// the expiry grace marker, and returns its attribution memo.
func (s zoneSetup) expiredChallenge(t *testing.T, ago time.Duration) (*mpp.Challenge, string) {
	t.Helper()
	return s.expiredChallengeWithMeta(t, ago, map[string]string{expiryGraceKey: "1"})
}

// expiredChallengeWithMeta is expiredChallenge with the given opaque meta.
func (s zoneSetup) expiredChallengeWithMeta(t *testing.T, ago time.Duration, meta map[string]string) (*mpp.Challenge, string) {
	t.Helper()
	request, err := s.method.BuildChargeRequest(server.ChargeParams{Amount: "1"})
	require.NoError(t, err)
	challenge := nonceChallenge("secret-key", testRealm, tempo.MethodName, tempo.IntentCharge, request,
		mpp.WithExpires(time.Now().Add(-ago).UTC().Format(time.RFC3339Nano)), mpp.WithMeta(meta))
	return challenge, tempo.EncodeAttribution(challenge.Realm, "", challenge.ID)
}

func requirePaymentExpired(t *testing.T, err error) {
	t.Helper()
	var paymentErr *mpp.PaymentError
	require.ErrorAs(t, err, &paymentErr)
	assert.Equal(t, mpp.ErrorTypePaymentExpired, paymentErr.Type)
}

// A zone credential presented within the grace after its challenge expired
// is accepted for a withdrawal that settled before the expiry, once.
func TestZoneCredentialGraceAcceptsSettlementBeforeExpiry(t *testing.T) {
	t.Parallel()
	s := newZoneGraceSetup(t, time.Minute)
	challenge, memo := s.expiredChallenge(t, time.Second)
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
	s.rpc.settledAt = time.Now().Add(-31 * time.Second)

	receipt, err := s.verify(challenge, zoneTagA, zoneTestID)
	require.NoError(t, err)
	assert.Equal(t, zoneSettlementHash, receipt.Reference)
	assert.Contains(t, s.rpc.methods, "eth_getBlockByNumber")

	_, err = s.verify(challenge, zoneTagA, zoneTestID)
	assert.ErrorContains(t, err, "zone withdrawal has already been used")
}

// A withdrawal that settled at or after the expiry is refused as expired.
func TestZoneCredentialGraceRejectsSettlementAfterExpiry(t *testing.T) {
	t.Parallel()
	s := newZoneGraceSetup(t, time.Minute)
	challenge, memo := s.expiredChallenge(t, time.Second)
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
	s.rpc.settledAt = time.Now()

	_, err := s.verify(challenge, zoneTagA, zoneTestID)
	requirePaymentExpired(t, err)

	// The refusal claimed nothing: the payment can't be redeemed later
	// either, but a fresh look sees the same answer.
	_, err = s.verify(challenge, zoneTagA, zoneTestID)
	requirePaymentExpired(t, err)
}

// After the grace, or with the default of none, an expired zone credential
// is refused before any RPC.
func TestZoneCredentialGraceEnds(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		grace, ago time.Duration
	}{
		"after the grace": {grace: time.Minute, ago: time.Minute + time.Second},
		"default grace":   {grace: 0, ago: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newZoneGraceSetup(t, tc.grace)
			challenge, memo := s.expiredChallenge(t, tc.ago)
			s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
			s.rpc.settledAt = time.Now().Add(-time.Hour)
			_, err := s.verify(challenge, zoneTagA, zoneTestID)
			requirePaymentExpired(t, err)
			assert.NotContains(t, s.rpc.methods, "eth_getTransactionReceipt")
		})
	}
}

// A challenge issued without the expiry grace marker, by an earlier release
// or by a server with no grace, gets no grace: its zone credential is
// refused at the expiry, before any RPC.
func TestZoneCredentialGraceRequiresMarker(t *testing.T) {
	t.Parallel()
	for name, meta := range map[string]map[string]string{
		"no marker":   nil,
		"other value": {expiryGraceKey: "true"},
		"other meta":  {"plan": "pro"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newZoneGraceSetup(t, time.Minute)
			challenge, memo := s.expiredChallengeWithMeta(t, time.Second, meta)
			s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
			s.rpc.settledAt = time.Now().Add(-time.Hour)
			_, err := s.verify(challenge, zoneTagA, zoneTestID)
			requirePaymentExpired(t, err)
			assert.NotContains(t, s.rpc.methods, "eth_getTransactionReceipt")
		})
	}
}

// Challenges carry the expiry grace marker exactly when a grace is
// configured.
func TestZoneCredentialGraceMarksIssuedChallenges(t *testing.T) {
	t.Parallel()
	const secret = "a-32-byte-or-longer-server-secret"
	for grace, want := range map[time.Duration]bool{0: false, time.Minute: true} {
		s := newZoneGraceSetup(t, grace)
		payment, err := server.New(s.method, testRealm, secret)
		require.NoError(t, err)
		result, err := payment.Charge(context.Background(), server.ChargeParams{Amount: "1"})
		require.NoError(t, err)
		require.True(t, result.IsChallenge())
		value, ok := result.Challenge.Opaque[expiryGraceKey]
		assert.Equal(t, want, ok, grace)
		if want {
			assert.Equal(t, "2", value)
		}
	}
}

// A relay verifies credentials itself, so it can't honor the grace.
func TestZoneCredentialGraceRejectedWithRelay(t *testing.T) {
	t.Parallel()
	_, err := New(Config{
		Currencies:      []string{testCurrency},
		Recipient:       zoneTestMerchant,
		ChainID:         tempo.ChainIDModerato,
		Relay:           &RelayConfig{APIBaseURL: "https://relay.example.com", APIKey: "key"},
		CredentialGrace: time.Minute,
	})
	assert.ErrorContains(t, err, "CredentialGrace is not supported with Relay")
}

// With expiring replay keys, a zone withdrawal's claim is held through the
// longest grace any verifier may grant, whatever this one's grace.
func TestZoneReplayClaimCoversFullGrace(t *testing.T) {
	t.Parallel()
	for _, grace := range []time.Duration{0, time.Minute} {
		rpc := &zoneRPC{}
		store := &expiringRecordingStore{MemoryStore: tempo.NewMemoryStore(), expiries: map[string]time.Time{}}
		method, err := New(Config{
			RPC:              rpc,
			Store:            store,
			ExpireReplayKeys: true,
			Currencies:       []string{testCurrency},
			Recipient:        zoneTestMerchant,
			ChainID:          tempo.ChainIDModerato,
			Zones:            &tempo.Zones{IDs: []uint32{zoneTestID}},
			CredentialGrace:  grace,
		})
		require.NoError(t, err)
		s := zoneSetup{rpc: rpc, method: method}
		challenge, memo := s.challenge(t, server.ChargeParams{})
		s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
		_, err = s.verify(challenge, zoneTagA, zoneTestID)
		require.NoError(t, err, grace)
		expires, err := parseExpires(challenge.Expires)
		require.NoError(t, err)
		want := expires.Add(replayClaimExpiryGrace + MaxCredentialGrace)
		require.NotEmpty(t, store.expiries, grace)
		for key, expiresAt := range store.expiries {
			assert.Truef(t, expiresAt.Equal(want), "%s expires at %s, want %s", key, expiresAt, want)
		}
	}
}

// For a challenge marked by an earlier release, only zone credentials get
// the grace.
func TestZoneCredentialGraceOnlyForZoneCredentials(t *testing.T) {
	t.Parallel()
	s := newZoneGraceSetup(t, time.Minute)
	intent := s.method.intent.(*Intent)
	challenge, _ := s.expiredChallenge(t, time.Second)
	zoneCredential := &mpp.Credential{Challenge: challenge.ToEcho(), Payload: map[string]any{"type": "zone"}}
	assert.Equal(t, time.Minute, intent.ExpiryGrace(zoneCredential))
	for _, kind := range []string{"hash", "transaction", "proof"} {
		credential := &mpp.Credential{Challenge: challenge.ToEcho(), Payload: map[string]any{"type": kind}}
		assert.Zero(t, intent.ExpiryGrace(credential), kind)
	}

	hashCredential := &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload:   map[string]any{"type": "hash", "hash": zoneSettlementHash},
		Source:    fmt.Sprintf("did:pkh:eip155:%d:%s", tempo.ChainIDModerato, zoneTestOther),
	}
	assert.ErrorIs(t, validateChallengeExpiry(hashCredential, intent.ExpiryGrace(hashCredential)), mpp.ErrorTypePaymentExpired)
	assert.NoError(t, validateChallengeExpiry(zoneCredential, intent.ExpiryGrace(zoneCredential)))
}

func TestZoneCredentialGraceValidation(t *testing.T) {
	t.Parallel()
	for _, grace := range []time.Duration{-time.Millisecond, MaxCredentialGrace + time.Millisecond} {
		_, err := New(Config{
			RPC:             &zoneRPC{},
			Store:           tempo.NewMemoryStore(),
			Currencies:      []string{testCurrency},
			Recipient:       zoneTestMerchant,
			ChainID:         tempo.ChainIDModerato,
			CredentialGrace: grace,
		})
		assert.ErrorContains(t, err, "CredentialGrace", grace)
	}
	assert.NotNil(t, newZoneGraceSetup(t, MaxCredentialGrace).method)
}

// A settlement redeemed by its zone credential is then refused as a hash
// credential.
func TestZoneSettlementRedeemedThenRefusedAsHashCredential(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, memo := s.challenge(t, server.ChargeParams{})
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
	s.rpc.transfers = true
	_, err := s.verify(challenge, zoneTagA, zoneTestID)
	require.NoError(t, err)

	_, err = s.method.intent.Verify(context.Background(), &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload:   map[string]any{"type": "hash", "hash": zoneSettlementHash},
		Source:    fmt.Sprintf("did:pkh:eip155:%d:%s", tempo.ChainIDModerato, zone.PortalAddress(zoneTestID).Hex()),
	}, challenge.Request)
	require.Error(t, err)
}

// A portal's transfer never redeems a hash credential, whatever its source,
// and its zone credential still redeems once.
func TestZonePortalTransferRefusedAsHashCredential(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, memo := s.challenge(t, server.ChargeParams{})
	s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
	s.rpc.transfers = true
	s.rpc.onlyTransfers = true
	for source, want := range map[string]string{
		fmt.Sprintf("did:pkh:eip155:%d:%s", tempo.ChainIDModerato, zone.PortalAddress(zoneTestID).Hex()): "receipt does not satisfy the charge request",
		"": "must include a source",
	} {
		_, err := s.method.intent.Verify(context.Background(), &mpp.Credential{
			Challenge: challenge.ToEcho(),
			Payload:   map[string]any{"type": "hash", "hash": zoneSettlementHash},
			Source:    source,
		}, challenge.Request)
		require.ErrorContains(t, err, want, source)
	}

	s.rpc.onlyTransfers = false
	_, err := s.verify(challenge, zoneTagA, zoneTestID)
	require.NoError(t, err)
	_, err = s.verify(challenge, zoneTagA, zoneTestID)
	assert.ErrorContains(t, err, "zone withdrawal has already been used")
}

// Transfer matching skips a portal's transfers even with no source to
// check, while the same transfer from another sender matches.
func TestReceiptMatchesSkipsPortalTransfers(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, memo := s.challenge(t, server.ChargeParams{})
	request, err := tempo.ParseChargeRequest(challenge.Request)
	require.NoError(t, err)
	credential := &mpp.Credential{Challenge: challenge.ToEcho(), Payload: map[string]any{"type": "hash", "hash": zoneSettlementHash}}
	receipt := func(from common.Address) map[string]any {
		return map[string]any{"logs": zoneTransferLogs(from, common.HexToAddress(zoneTestMerchant), big.NewInt(1_000_000), memo)}
	}
	payer := common.HexToAddress(zoneTestOther)
	assert.True(t, receiptMatches(receipt(payer), credential, request, ""))
	assert.True(t, receiptMatches(receipt(payer), credential, request, payer.Hex()))
	for _, portal := range []common.Address{zone.PortalAddress(zoneTestID), zone.PortalAddress(6), zone.PortalAddress(7)} {
		assert.False(t, receiptMatches(receipt(portal), credential, request, ""), portal.Hex())
		assert.False(t, receiptMatches(receipt(portal), credential, request, portal.Hex()), portal.Hex())
	}
}

// A log of the charge currency that is neither a Transfer nor a
// TransferWithMemo is skipped whatever its topics, while a Transfer with a
// malformed address topic still rejects the receipt.
func TestReceiptMatchesSkipsNonTransferLogsWithShortTopics(t *testing.T) {
	t.Parallel()
	s := newZoneSetup(t, nil)
	challenge, memo := s.challenge(t, server.ChargeParams{})
	request, err := tempo.ParseChargeRequest(challenge.Request)
	require.NoError(t, err)
	credential := &mpp.Credential{Challenge: challenge.ToEcho(), Payload: map[string]any{"type": "hash", "hash": zoneSettlementHash}}
	payer := common.HexToAddress(zoneTestOther)
	logs := zoneTransferLogs(payer, common.HexToAddress(zoneTestMerchant), big.NewInt(1_000_000), memo)
	other := map[string]any{"address": testCurrency, "topics": []any{common.HexToHash("0xabcd").Hex(), "0x1", "0x2"}, "data": "0x"}
	assert.True(t, receiptMatches(map[string]any{"logs": append([]any{other}, logs...)}, credential, request, ""))
	malformed := map[string]any{"address": testCurrency, "topics": []any{tempo.TransferTopic.Hex(), "0x1", "0x2"}, "data": "0x01"}
	assert.False(t, receiptMatches(map[string]any{"logs": append([]any{malformed}, logs...)}, credential, request, ""))
}

// zoneTransferLogs returns the TIP-20 Transfer and TransferWithMemo logs of a
// transfer of amount from from to to with memo.
func zoneTransferLogs(from, to common.Address, amount *big.Int, memo string) []any {
	data := hexutil.Encode(common.BigToHash(amount).Bytes())
	fromTopic := common.BytesToHash(from.Bytes()).Hex()
	toTopic := common.BytesToHash(to.Bytes()).Hex()
	return []any{
		map[string]any{"address": testCurrency, "topics": []any{tempo.TransferTopic.Hex(), fromTopic, toTopic}, "data": data},
		map[string]any{"address": testCurrency, "topics": []any{tempo.TransferWithMemoTopic.Hex(), fromTopic, toTopic, common.HexToHash(memo).Hex()}, "data": data},
	}
}

// Through server.Mpp, whose expiry check runs before the intent's, an
// expired zone credential is accepted only within the grace, and a hash
// credential of an expired challenge is refused.
func TestZoneCredentialGraceThroughMpp(t *testing.T) {
	t.Parallel()
	const secret = "a-32-byte-or-longer-server-secret"
	for name, tc := range map[string]struct {
		grace    time.Duration
		kind     string
		expired  bool
		unmarked bool
	}{
		"zone within grace":  {grace: time.Minute, kind: "zone"},
		"zone without grace": {grace: 0, kind: "zone", expired: true},
		"hash within grace":  {grace: time.Minute, kind: "hash", expired: true},
		"zone, no marker":    {grace: time.Minute, kind: "zone", expired: true, unmarked: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newZoneGraceSetup(t, tc.grace)
			payment, err := server.New(s.method, testRealm, secret)
			require.NoError(t, err)
			request, err := s.method.BuildChargeRequest(server.ChargeParams{Amount: "1"})
			require.NoError(t, err)
			opts := []mpp.ChallengeOption{mpp.WithExpires(time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano))}
			if !tc.unmarked {
				opts = append(opts, mpp.WithMeta(map[string]string{expiryGraceKey: "1"}))
			}
			challenge := nonceChallenge(secret, testRealm, tempo.MethodName, tempo.IntentCharge, request, opts...)
			memo := tempo.EncodeAttribution(challenge.Realm, "", challenge.ID)
			s.rpc.withdrawals = []zoneWithdrawalFixture{{senderTag: zoneTagA, memo: memo}}
			s.rpc.settledAt = time.Now().Add(-30 * time.Second)
			payload := map[string]any{"type": "zone", "hash": zoneSettlementHash, "senderTag": zoneTagA, "zoneId": int64(zoneTestID)}
			credential := &mpp.Credential{Challenge: challenge.ToEcho(), Payload: payload}
			if tc.kind == "hash" {
				credential.Payload = map[string]any{"type": "hash", "hash": zoneSettlementHash}
				credential.Source = fmt.Sprintf("did:pkh:eip155:%d:%s", tempo.ChainIDModerato, zoneTestOther)
			}
			authorization, err := mpp.FormatCredential(credential)
			require.NoError(t, err)

			result, err := payment.Charge(context.Background(), server.ChargeParams{Amount: "1", Authorization: authorization})
			if tc.expired {
				requirePaymentExpired(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result.Receipt)
			assert.Equal(t, zoneSettlementHash, result.Receipt.Reference)
		})
	}
}
