package chargeserver

import (
	"context"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporpc "github.com/tempoxyz/tempo-go/pkg/client"

	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

const hashGraceTxHash = "0x00000000000000000000000000000000000000000000000000000000000000aa"

var hashGraceSender = common.HexToAddress("0x00000000000000000000000000000000000000c1")

// hashGraceRPC answers the receipt of one pushed transaction and the
// timestamp of the block that mined it.
type hashGraceRPC struct {
	receipt map[string]any
	// minedAt is the timestamp of the transaction's block.
	minedAt time.Time
	methods []string
}

func (r *hashGraceRPC) GetChainID(context.Context) (uint64, error) {
	return uint64(tempo.ChainIDModerato), nil
}

func (r *hashGraceRPC) GetTransactionCount(context.Context, string) (uint64, error) { return 0, nil }

func (r *hashGraceRPC) SendRawTransaction(context.Context, string) (string, error) {
	return "", fmt.Errorf("unexpected send")
}

func (r *hashGraceRPC) SendRequest(_ context.Context, method string, _ ...interface{}) (*temporpc.JSONRPCResponse, error) {
	r.methods = append(r.methods, method)
	switch method {
	case "eth_getTransactionReceipt":
		return &temporpc.JSONRPCResponse{Result: r.receipt}, nil
	case "eth_getBlockByNumber":
		return &temporpc.JSONRPCResponse{Result: map[string]any{"number": "0x10", "timestamp": hexutil.EncodeUint64(uint64(r.minedAt.Unix()))}}, nil
	default:
		return nil, fmt.Errorf("unexpected rpc method %q", method)
	}
}

type hashGraceSetup struct {
	rpc    *hashGraceRPC
	method *Method
}

func newHashGraceSetup(t *testing.T, config Config) hashGraceSetup {
	t.Helper()
	rpc := &hashGraceRPC{}
	config.RPC = rpc
	if config.Store == nil {
		config.Store = tempo.NewMemoryStore()
	}
	config.Currencies = []string{testCurrency}
	config.Recipient = testRecipient
	config.ChainID = tempo.ChainIDModerato
	method, err := New(config)
	require.NoError(t, err)
	return hashGraceSetup{rpc: rpc, method: method}
}

// challenge issues a challenge for 1 unit, bound with secret, that expired
// ago (a negative ago expires in the future), with the given opaque meta.
func (s hashGraceSetup) challenge(t *testing.T, secret string, ago time.Duration, meta map[string]string) *mpp.Challenge {
	t.Helper()
	request, err := s.method.BuildChargeRequest(server.ChargeParams{Amount: "1"})
	require.NoError(t, err)
	return mpptest.NewChallenge(secret, testRealm, tempo.MethodName, tempo.IntentCharge, request,
		mpp.WithExpires(time.Now().Add(-ago).UTC().Format(time.RFC3339Nano)), mpp.WithMeta(meta))
}

// credential points the RPC at the receipt of a transaction paying challenge
// with its attribution memo, and returns a hash credential naming it.
func (s hashGraceSetup) credential(t *testing.T, challenge *mpp.Challenge) *mpp.Credential {
	t.Helper()
	request, err := tempo.ParseChargeRequest(challenge.Request)
	require.NoError(t, err)
	memo := tempo.EncodeAttribution(challenge.Realm, "", challenge.ID)
	amount, ok := new(big.Int).SetString(request.Amount, 10)
	require.True(t, ok)
	s.rpc.receipt = map[string]any{
		"status":      "0x1",
		"blockNumber": "0x10",
		"logs": []any{
			transferLog(testCurrency, hashGraceSender.Hex(), testRecipient, amount, ""),
			transferLog(testCurrency, hashGraceSender.Hex(), testRecipient, amount, common.HexToHash(memo).Hex()),
		},
	}
	return &mpp.Credential{
		Challenge: challenge.ToEcho(),
		Payload:   map[string]any{"type": "hash", "hash": hashGraceTxHash},
		Source:    fmt.Sprintf("did:pkh:eip155:%d:%s", tempo.ChainIDModerato, hashGraceSender.Hex()),
	}
}

func hashGraceMeta(value string) map[string]string {
	return map[string]string{challengemeta.ExpiryGraceKey: value}
}

// A hash credential presented within the grace after its challenge expired is
// accepted for a transaction mined before the expiry, once: a replay within
// the grace is refused before the chain is read.
func TestHashCredentialGraceAcceptsTransactionMinedBeforeExpiry(t *testing.T) {
	t.Parallel()
	s := newHashGraceSetup(t, Config{CredentialGrace: time.Minute})
	challenge := s.challenge(t, "secret-key", time.Second, hashGraceMeta(challengemeta.ExpiryGraceValue))
	credential := s.credential(t, challenge)
	s.rpc.minedAt = time.Now().Add(-30 * time.Second)

	receipt, err := s.method.intent.Verify(context.Background(), credential, challenge.Request)
	require.NoError(t, err)
	assert.Equal(t, hashGraceTxHash, receipt.Reference)
	assert.Contains(t, s.rpc.methods, "eth_getBlockByNumber")

	s.rpc.methods = nil
	_, err = s.method.intent.Verify(context.Background(), credential, challenge.Request)
	assert.ErrorContains(t, err, "already used")
	assert.Empty(t, s.rpc.methods)
}

// A transaction mined at or after the expiry is refused as expired.
func TestHashCredentialGraceRejectsTransactionMinedAfterExpiry(t *testing.T) {
	t.Parallel()
	s := newHashGraceSetup(t, Config{CredentialGrace: time.Minute})
	challenge := s.challenge(t, "secret-key", time.Second, hashGraceMeta(challengemeta.ExpiryGraceValue))
	credential := s.credential(t, challenge)
	s.rpc.minedAt = time.Now()

	_, err := s.method.intent.Verify(context.Background(), credential, challenge.Request)
	requirePaymentExpired(t, err)
}

// With no grace (the default), after the grace, without the marker or for a
// challenge whose marker an earlier release issued, an expired hash
// credential is refused before any RPC.
func TestHashCredentialGraceRefusedWithoutGrace(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		grace time.Duration
		ago   time.Duration
		meta  map[string]string
	}{
		"default grace":   {grace: 0, ago: time.Second, meta: hashGraceMeta(challengemeta.ExpiryGraceValue)},
		"after the grace": {grace: time.Minute, ago: time.Minute + time.Second, meta: hashGraceMeta(challengemeta.ExpiryGraceValue)},
		"legacy marker":   {grace: time.Minute, ago: time.Second, meta: hashGraceMeta(challengemeta.LegacyExpiryGraceValue)},
		"no marker":       {grace: time.Minute, ago: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newHashGraceSetup(t, Config{CredentialGrace: tc.grace})
			challenge := s.challenge(t, "secret-key", tc.ago, tc.meta)
			credential := s.credential(t, challenge)
			s.rpc.minedAt = time.Now().Add(-time.Hour)
			_, err := s.method.intent.Verify(context.Background(), credential, challenge.Request)
			requirePaymentExpired(t, err)
			assert.NotContains(t, s.rpc.methods, "eth_getTransactionReceipt")
		})
	}
}

// Only hash and zone credentials get the grace, and a hash credential only
// for the marker this release issues.
func TestCredentialGraceCredentialTypes(t *testing.T) {
	t.Parallel()
	s := newHashGraceSetup(t, Config{CredentialGrace: time.Minute})
	intent := s.method.intent.(*Intent)
	for marker, want := range map[string]map[string]time.Duration{
		challengemeta.ExpiryGraceValue:       {"hash": time.Minute, "zone": time.Minute, "transaction": 0, "proof": 0},
		challengemeta.LegacyExpiryGraceValue: {"hash": 0, "zone": time.Minute, "transaction": 0, "proof": 0},
		"":                                   {"hash": 0, "zone": 0, "transaction": 0, "proof": 0},
	} {
		for kind, grace := range want {
			credential := &mpp.Credential{
				Challenge: mpp.ChallengeEcho{Opaque: hashGraceMeta(marker)},
				Payload:   map[string]any{"type": kind},
			}
			assert.Equal(t, grace, intent.ExpiryGrace(credential), "%s with marker %q", kind, marker)
		}
	}
}

// With expiring replay keys, a transaction hash paying a challenge issued
// with this release's marker is claimed through the longest grace any
// verifier may grant; one paying a challenge without it only until the
// expiry, as before.
func TestHashReplayClaimCoversFullGrace(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		meta  map[string]string
		grace time.Duration
	}{
		"marked":        {meta: hashGraceMeta(challengemeta.ExpiryGraceValue), grace: MaxCredentialGrace},
		"legacy marker": {meta: hashGraceMeta(challengemeta.LegacyExpiryGraceValue)},
		"unmarked":      {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := &expiringRecordingStore{MemoryStore: tempo.NewMemoryStore(), expiries: map[string]time.Time{}}
			s := newHashGraceSetup(t, Config{Store: store, ExpireReplayKeys: true, CredentialGrace: time.Minute})
			challenge := s.challenge(t, "secret-key", -time.Minute, tc.meta)
			credential := s.credential(t, challenge)
			_, err := s.method.intent.Verify(context.Background(), credential, challenge.Request)
			require.NoError(t, err)
			expires, err := parseExpires(challenge.Expires)
			require.NoError(t, err)
			want := expires.Add(replayClaimExpiryGrace + tc.grace)
			require.NotEmpty(t, store.expiries)
			for key, expiresAt := range store.expiries {
				assert.Truef(t, expiresAt.Equal(want), "%s expires at %s, want %s", key, expiresAt, want)
			}
		})
	}
}

// Through server.Mpp, whose expiry check runs before the intent's, issued
// challenges carry this release's marker and a late hash credential is
// accepted within the grace.
func TestHashCredentialGraceThroughMpp(t *testing.T) {
	t.Parallel()
	const secret = "a-32-byte-or-longer-server-secret"
	s := newHashGraceSetup(t, Config{CredentialGrace: time.Minute})
	payment, err := server.New(s.method, testRealm, secret)
	require.NoError(t, err)
	issued, err := payment.Charge(context.Background(), server.ChargeParams{Amount: "1"})
	require.NoError(t, err)
	require.True(t, issued.IsChallenge())
	assert.Equal(t, challengemeta.ExpiryGraceValue, issued.Challenge.Opaque[challengemeta.ExpiryGraceKey])

	challenge := s.challenge(t, secret, time.Second, hashGraceMeta(challengemeta.ExpiryGraceValue))
	credential := s.credential(t, challenge)
	s.rpc.minedAt = time.Now().Add(-30 * time.Second)
	authorization, err := mpp.FormatCredential(credential)
	require.NoError(t, err)
	result, err := payment.Charge(context.Background(), server.ChargeParams{Amount: "1", Authorization: authorization})
	require.NoError(t, err)
	require.NotNil(t, result.Receipt)
	assert.Equal(t, hashGraceTxHash, result.Receipt.Reference)
}

// CredentialGrace replaces the deprecated ZoneCredentialGrace, which still
// sets it; CredentialGrace wins when both are set.
func TestCredentialGraceDeprecatedAlias(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		config Config
		want   time.Duration
	}{
		"new":     {config: Config{CredentialGrace: time.Minute}, want: time.Minute},
		"old":     {config: Config{ZoneCredentialGrace: 2 * time.Minute}, want: 2 * time.Minute},
		"both":    {config: Config{CredentialGrace: time.Minute, ZoneCredentialGrace: 2 * time.Minute}, want: time.Minute},
		"default": {},
	} {
		s := newHashGraceSetup(t, tc.config)
		intent := s.method.intent.(*Intent)
		assert.Equal(t, tc.want, intent.credentialGrace, name)
		assert.Equal(t, tc.want > 0, intent.IssuesExpiryGrace(), name)
	}
}

// A relay verifies credentials itself, so it can't honor the grace under
// either name.
func TestCredentialGraceRejectedWithRelay(t *testing.T) {
	t.Parallel()
	for _, config := range []Config{{CredentialGrace: time.Minute}, {ZoneCredentialGrace: time.Minute}} {
		config.Currencies = []string{testCurrency}
		config.Recipient = testRecipient
		config.ChainID = tempo.ChainIDModerato
		config.Relay = &RelayConfig{APIBaseURL: "https://relay.example.com", APIKey: "key"}
		_, err := New(config)
		assert.ErrorContains(t, err, "CredentialGrace is not supported with Relay")
	}
}
