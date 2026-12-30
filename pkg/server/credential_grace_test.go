package server

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"
	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// depositMethod is a push method: the payer sends the payment, then presents
// its transaction hash. It counts the calls of its hooks.
type depositMethod struct {
	intent                Intent
	validated, broadcasts int
	// used are the hashes its Broadcast accepted, which two methods can share.
	used map[string]bool
}

func (m *depositMethod) Name() string               { return "deposit" }
func (m *depositMethod) Intents() map[string]Intent { return map[string]Intent{"charge": m.intent} }

func newDeposit(t *testing.T, grace time.Duration, split bool) (*Mpp, *depositMethod) {
	t.Helper()
	method := &depositMethod{used: map[string]bool{}}
	hooks := IntentHooks{
		Broadcast: func(_ context.Context, credential *mpp.Credential, _ map[string]any) (*mpp.Receipt, error) {
			method.broadcasts++
			hash, ok := credential.Payload["hash"].(string)
			if !ok {
				return nil, mpp.ErrInvalidPayload("hash is required")
			}
			if method.used[hash] {
				return nil, mpp.ErrCredentialReplayed(credential.Challenge.ID)
			}
			method.used[hash] = true
			return mpp.Success("deposit", hash), nil
		},
		CredentialGrace: grace,
	}
	if split {
		hooks.Validate = func(_ context.Context, credential *mpp.Credential, _ map[string]any) (*Validation, error) {
			method.validated++
			return &Validation{Credential: credential}, nil
		}
	}
	intent, err := NewIntent("charge", hooks)
	require.NoError(t, err)
	method.intent = intent
	payment, err := New(method, composeRealm, composeSecret)
	require.NoError(t, err)
	return payment, method
}

func depositParams() ChargeParams {
	return ChargeParams{Amount: "1", Expires: mpp.ExpiresIn(time.Minute), Meta: map[string]string{"plan": "pro"}}
}

// depositRequest is a request presenting hash as the payment for challenge.
func depositRequest(challenge *mpp.Challenge, payload map[string]any) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/resource", nil)
	if challenge != nil {
		r.Header.Set(mpp.HeaderAuthorization, mpptest.FormatCredential(challenge.NewCredential(payload)))
	}
	return r
}

func issueDeposit(t *testing.T, payment *Mpp) *mpp.Challenge {
	t.Helper()
	result, err := payment.ChargeRequest(depositRequest(nil, nil), depositParams())
	require.NoError(t, err)
	require.NotNil(t, result.Challenge)
	return result.Challenge
}

var depositHash = map[string]any{"hash": "tx-1"}

func TestCredentialGraceBoundAtIssuance(t *testing.T) {
	t.Parallel()
	const second = time.Second
	for name, tt := range map[string]struct {
		issued, now time.Duration
		// grace is what a Credential gets past its one-minute Challenge.
		grace  time.Duration
		marker string
	}{
		"no grace":                       {},
		"accepted within the grace":      {issued: 30 * second, now: 30 * second, grace: 30 * second, marker: "ms=30000"},
		"a longer one does not extend":   {issued: 30 * second, now: 90 * second, grace: 30 * second, marker: "ms=30000"},
		"a shorter one shortens":         {issued: 90 * second, now: 30 * second, grace: 30 * second, marker: "ms=90000"},
		"issued without it":              {now: 30 * second},
		"removed since":                  {issued: 30 * second, marker: "ms=30000"},
		"a single millisecond is enough": {issued: time.Millisecond, now: second, grace: time.Millisecond, marker: "ms=1"},
	} {
		for _, split := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					issuer, _ := newDeposit(t, tt.issued, split)
					payment, method := newDeposit(t, tt.now, split)
					challenge := issueDeposit(t, issuer)
					marker, marked := challenge.Opaque[expiryGraceKey]
					assert.Equal(t, tt.marker, marker)
					assert.Equal(t, tt.marker != "", marked)
					expires, err := mpp.ParseExpires(challenge.Expires)
					require.NoError(t, err)

					time.Sleep(time.Until(expires.Add(tt.grace)) - time.Nanosecond)
					result, err := payment.ChargeRequest(depositRequest(challenge, depositHash), depositParams())
					require.NoError(t, err)
					assert.Equal(t, "tx-1", result.Receipt.Reference)
					assert.Equal(t, 1, method.broadcasts)

					time.Sleep(time.Nanosecond)
					_, err = payment.ChargeRequest(depositRequest(challenge, map[string]any{"hash": "tx-2"}), depositParams())
					require.ErrorIs(t, err, mpp.ErrorTypePaymentExpired)
					assert.Equal(t, 1, method.broadcasts, "rejected before the method runs")
					if split {
						assert.Equal(t, 1, method.validated)
					}
				})
			})
		}
	}
}

func TestCredentialGraceWithoutRoute(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		payment, method := newDeposit(t, 30*time.Second, true)
		credential := issueDeposit(t, payment).NewCredential(depositHash)
		time.Sleep(61 * time.Second)
		_, err := payment.ValidateCredential(t.Context(), credential)
		require.NoError(t, err)
		_, err = payment.BroadcastCredential(t.Context(), credential)
		require.NoError(t, err)
		time.Sleep(30 * time.Second)
		_, err = payment.ValidateCredential(t.Context(), credential)
		require.ErrorIs(t, err, mpp.ErrorTypePaymentExpired)
		assert.Equal(t, 1, method.broadcasts)
	})
}

func TestCredentialGraceInvalidPayload(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		payment, _ := newDeposit(t, 30*time.Second, false)
		challenge := issueDeposit(t, payment)
		time.Sleep(61 * time.Second)
		_, err := payment.ChargeRequest(depositRequest(challenge, map[string]any{"hash": 1}), depositParams())
		require.ErrorIs(t, err, mpp.ErrorTypeInvalidPayload)
	})
}

// The marker is bound by the Challenge ID, and only one with a length counts.
func TestCredentialGraceMarkers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		payment, method := newDeposit(t, 30*time.Second, false)
		plain, _ := newDeposit(t, 0, false)

		// Only the marker differs from the Challenge issued.
		forged := *issueDeposit(t, plain)
		forged.Opaque = maps.Clone(forged.Opaque)
		forged.Opaque[expiryGraceKey] = "ms=30000"
		lengthened := *issueDeposit(t, payment)
		lengthened.Opaque = maps.Clone(lengthened.Opaque)
		require.Equal(t, "ms=30000", lengthened.Opaque[expiryGraceKey])
		lengthened.Opaque[expiryGraceKey] = "ms=90000"
		request := issueDeposit(t, plain).Request
		signed := func(marker string) *mpp.Challenge {
			return mpptest.NewChallenge(composeSecret, composeRealm, "deposit", "charge", request,
				mpp.WithExpires(mpp.ExpiresIn(time.Minute)),
				mpp.WithMeta(map[string]string{"plan": "pro", "_mppx_scope": "GET /resource", expiryGraceKey: marker}))
		}
		other := map[string]*mpp.Challenge{}
		for _, marker := range []string{challengemeta.ExpiryGraceValue, challengemeta.LegacyExpiryGraceValue, "", "ms=", "ms=-1", "ms=1.5", "ms=30000 ", "MS=30000", "30000"} {
			other[marker] = signed(marker)
		}
		accepted := map[string]*mpp.Challenge{"other SDK": signed("ms=30000"), "huge": signed("ms=99999999999999999999999")}
		time.Sleep(61 * time.Second)

		for _, challenge := range []*mpp.Challenge{&forged, &lengthened} {
			_, err := payment.ChargeRequest(depositRequest(challenge, depositHash), depositParams())
			require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
		}
		for marker, challenge := range other {
			_, err := payment.ChargeRequest(depositRequest(challenge, depositHash), depositParams())
			assert.ErrorIs(t, err, mpp.ErrorTypePaymentExpired, "marker %q", marker)
		}
		assert.Zero(t, method.broadcasts)
		for name, challenge := range accepted {
			_, err := payment.ChargeRequest(depositRequest(challenge, map[string]any{"hash": name}), depositParams())
			assert.NoError(t, err, name)
		}
	})
}

func TestNewIntentCredentialGrace(t *testing.T) {
	t.Parallel()
	broadcast := func(context.Context, *mpp.Credential, map[string]any) (*mpp.Receipt, error) { return nil, nil }
	for _, grace := range []time.Duration{-time.Second, time.Microsecond, time.Second + time.Nanosecond} {
		_, err := NewIntent("charge", IntentHooks{Broadcast: broadcast, CredentialGrace: grace})
		assert.ErrorContains(t, err, `intent "charge": CredentialGrace must be a non-negative whole number of milliseconds`)
	}
}

// Offers with the same terms and different graces issue different markers:
// the one with the Credential's marker gets it, else the one that gives it the
// longest grace.
func TestComposeCredentialGrace(t *testing.T) {
	t.Parallel()
	const second = time.Second
	for name, tt := range map[string]struct {
		issued time.Duration
		offers []time.Duration
		want   int
	}{
		"no grace after one":           {offers: []time.Duration{30 * second, 0}, want: 1},
		"grace after none":             {issued: 30 * second, offers: []time.Duration{0, 30 * second}, want: 1},
		"shorter after longer":         {issued: 30 * second, offers: []time.Duration{90 * second, 30 * second}, want: 1},
		"longer after shorter":         {issued: 90 * second, offers: []time.Duration{30 * second, 90 * second}, want: 1},
		"changed: the longest grace":   {issued: 60 * second, offers: []time.Duration{10 * second, 50 * second, 20 * second}, want: 1},
		"changed: the first of equals": {issued: 60 * second, offers: []time.Duration{0, 90 * second, 80 * second}, want: 1},
	} {
		for _, transport := range []string{"http", "other"} {
			t.Run(name+"/"+transport, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					params := depositParams()
					params.MppxScope = "GET /resource"
					var offers []Offer
					var methods []*depositMethod
					for _, grace := range tt.offers {
						payment, method := newDeposit(t, grace, false)
						offers = append(offers, Offer{Mpp: payment, Params: params})
						methods = append(methods, method)
					}
					issuer, _ := newDeposit(t, tt.issued, false)
					issued, err := issuer.ChargeRequest(depositRequest(nil, nil), params)
					require.NoError(t, err)

					time.Sleep(time.Minute - second)
					if tt.issued > 0 {
						time.Sleep(6 * second)
					}
					r := depositRequest(issued.Challenge, depositHash)
					var result *ChargeResult
					if transport == "http" {
						result, err = ComposeRequest(r, offers...)
					} else {
						result, err = Compose(t.Context(), r.Header.Get(mpp.HeaderAuthorization), offers...)
					}
					require.NoError(t, err)
					assert.Equal(t, "tx-1", result.Receipt.Reference)
					for i, method := range methods {
						assert.Equal(t, map[bool]int{true: 1}[i == tt.want], method.broadcasts, "offer %d", i)
					}
				})
			})
		}
	}
}

// Offers with the same terms and different secret keys: only the one that
// issued the Challenge can accept its Credential, whatever their graces.
func TestComposeCredentialGraceOtherKey(t *testing.T) {
	t.Parallel()
	const otherSecret = "another-secret-key-minimum-32-bytes!"
	for name, tt := range map[string]struct {
		// graces are those of an offer that issued the Challenge, before its
		// grace changed, and of one with another key.
		issuer, other time.Duration
		// rotated gives the issuer a new key and the old one as previous.
		rotated bool
	}{
		"grace enabled since":   {issuer: 30 * time.Second},
		"longer grace on other": {issuer: 0, other: 30 * time.Second},
		"after a key rotation":  {issuer: 30 * time.Second, rotated: true},
	} {
		for _, issuerFirst := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					plain, _ := newDeposit(t, 0, false)
					challenge := issueDeposit(t, plain)
					issuer, issuerMethod := newDeposit(t, tt.issuer, false)
					if tt.rotated {
						var err error
						issuer, err = New(issuerMethod, composeRealm, otherSecret+"-new", WithPreviousSecretKeys(composeSecret))
						require.NoError(t, err)
					}
					_, otherMethod := newDeposit(t, tt.other, false)
					other, err := New(otherMethod, composeRealm, otherSecret)
					require.NoError(t, err)
					offers := []Offer{{Mpp: issuer, Params: depositParams()}, {Mpp: other, Params: depositParams()}}
					if !issuerFirst {
						slices.Reverse(offers)
					}

					result, err := ComposeRequest(depositRequest(challenge, depositHash), offers...)
					require.NoError(t, err)
					assert.Equal(t, "tx-1", result.Receipt.Reference)
					assert.Equal(t, 1, issuerMethod.broadcasts)
					assert.Zero(t, otherMethod.broadcasts)

					// With no offer that issued it, the Credential is refused.
					_, err = ComposeRequest(depositRequest(challenge, depositHash), Offer{Mpp: other, Params: depositParams()})
					require.ErrorIs(t, err, mpp.ErrorTypeInvalidChallenge)
				})
			})
		}
	}
}

// Offers with the same terms, of which one binds a body: a Credential goes to
// the one whose body digest it carries, or doesn't, whatever their graces.
func TestComposeCredentialGraceBodyDigest(t *testing.T) {
	t.Parallel()
	for name, withBody := range map[string]bool{"issued with a digest": true, "issued without one": false} {
		for _, issuerFirst := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					plain, bound := depositParams(), depositParams()
					bound.Body = []byte("order")
					issuerParams, otherParams := plain, bound
					if withBody {
						issuerParams, otherParams = bound, plain
					}
					before, _ := newDeposit(t, 0, false)
					issued, err := before.Charge(t.Context(), issuerParams)
					require.NoError(t, err)
					// The issuer enabled a grace since, so the other offer's
					// marker is the Challenge's.
					issuer, issuerMethod := newDeposit(t, 30*time.Second, false)
					other, otherMethod := newDeposit(t, 0, false)
					offers := []Offer{{Mpp: issuer, Params: issuerParams}, {Mpp: other, Params: otherParams}}
					if !issuerFirst {
						slices.Reverse(offers)
					}
					result, err := Compose(t.Context(), mpptest.FormatCredential(issued.Challenge.NewCredential(depositHash)), offers...)
					require.NoError(t, err)
					assert.Equal(t, "tx-1", result.Receipt.Reference)
					assert.Equal(t, 1, issuerMethod.broadcasts)
					assert.Zero(t, otherMethod.broadcasts)
				})
			})
		}
	}
}

// graceUnavailableMethod can't build its offers.
type graceUnavailableMethod struct {
	depositMethod
	err error
}

func (m *graceUnavailableMethod) BuildChargeRequest(ChargeParams) (map[string]any, error) {
	return nil, m.err
}

// Looking for a better grace never rejects a Credential an offer accepts.
func TestComposeCredentialGraceSkipsBrokenLaterOffer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		issuer, _ := newDeposit(t, 0, false)
		payment, method := newDeposit(t, 30*time.Second, false)
		broken := &graceUnavailableMethod{depositMethod: *method, err: assert.AnError}
		brokenPayment, err := New(broken, composeRealm, composeSecret)
		require.NoError(t, err)
		challenge := issueDeposit(t, issuer)
		result, err := ComposeRequest(depositRequest(challenge, depositHash),
			Offer{Mpp: payment, Params: depositParams()}, Offer{Mpp: brokenPayment, Params: depositParams()})
		require.NoError(t, err)
		assert.Equal(t, "tx-1", result.Receipt.Reference)
	})
}

// A payment recorded for good is refused with a second Challenge, on a server
// with another grace that shares the record.
func TestCredentialGraceSharedRecord(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		short, shortMethod := newDeposit(t, 30*time.Second, false)
		long, longMethod := newDeposit(t, 90*time.Second, false)
		longMethod.used = shortMethod.used
		first := issueDeposit(t, long)
		time.Sleep(30 * time.Second)
		second := issueDeposit(t, long)
		time.Sleep(40 * time.Second)
		_, err := short.ChargeRequest(depositRequest(first, depositHash), depositParams())
		require.NoError(t, err)
		time.Sleep(90 * time.Second)
		_, err = long.ChargeRequest(depositRequest(first, depositHash), depositParams())
		require.ErrorIs(t, err, mpp.ErrorTypePaymentExpired)
		_, err = long.ChargeRequest(depositRequest(second, depositHash), depositParams())
		require.Equal(t, "credential_replayed", mpp.ErrorCode(err))
	})
}
