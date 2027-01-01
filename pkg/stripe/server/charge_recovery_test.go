package chargeserver_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/stripe"
	stripeclient "github.com/tempoxyz/mpp-go/pkg/stripe/client"
	stripecharge "github.com/tempoxyz/mpp-go/pkg/stripe/server"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// reply is one scripted Stripe answer.
type reply struct {
	status   int
	body     string
	replayed bool
	// drop closes the connection without an answer.
	drop bool
}

func succeeded(replayed bool) reply {
	return reply{status: http.StatusOK, body: `{"id":"pi_123","status":"succeeded"}`, replayed: replayed}
}

func intentStatus(status string, replayed bool) reply {
	return reply{status: http.StatusOK, body: `{"id":"pi_123","status":"` + status + `"}`, replayed: replayed}
}

// call is one request the scripted Stripe received.
type call struct {
	method  string
	path    string
	form    url.Values
	headers http.Header
}

// scriptedStripe answers PaymentIntent creates and retrieves from queues.
type scriptedStripe struct {
	mu        sync.Mutex
	creates   []reply
	retrieves []reply
	calls     []call
	server    *httptest.Server
}

func newScriptedStripe(t *testing.T) *scriptedStripe {
	t.Helper()
	fake := &scriptedStripe{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		fake.mu.Lock()
		fake.calls = append(fake.calls, call{method: r.Method, path: r.URL.Path, form: r.PostForm, headers: r.Header.Clone()})
		queue := &fake.creates
		if r.Method == http.MethodGet {
			queue = &fake.retrieves
		}
		if len(*queue) == 0 {
			fake.mu.Unlock()
			t.Errorf("unexpected Stripe request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		next := (*queue)[0]
		*queue = (*queue)[1:]
		fake.mu.Unlock()
		if next.drop {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		if next.replayed {
			w.Header().Set("Idempotent-Replayed", "true")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(next.status)
		_, _ = w.Write([]byte(next.body))
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *scriptedStripe) script(creates ...reply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates = append(f.creates, creates...)
}

func (f *scriptedStripe) scriptRetrieve(retrieves ...reply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retrieves = append(f.retrieves, retrieves...)
}

func (f *scriptedStripe) recorded(method string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var calls []call
	for _, c := range f.calls {
		if c.method == method {
			calls = append(calls, c)
		}
	}
	return calls
}

func recoveryServer(t *testing.T, fake *scriptedStripe, mutate func(*stripecharge.Config)) *server.Mpp {
	t.Helper()
	config := stripecharge.Config{
		Store:     tempo.NewMemoryStore(),
		APIBase:   fake.server.URL,
		Currency:  "usd",
		Decimals:  2,
		NetworkID: "profile_123",
		SecretKey: stripeKey,
	}
	if mutate != nil {
		mutate(&config)
	}
	method, err := stripecharge.New(config)
	require.NoError(t, err)
	return newServer(t, method, realm, hmacSecret)
}

// credentialFor issues a Challenge for params and pays it with spt,
// returning the Authorization header and the Challenge ID.
func credentialFor(t *testing.T, payments *server.Mpp, params server.ChargeParams, spt string) (string, string) {
	t.Helper()
	ctx := context.Background()
	issued, err := payments.Charge(ctx, params)
	require.NoError(t, err)
	payer, err := stripeclient.New(stripeclient.Config{SPT: spt})
	require.NoError(t, err)
	credential, err := payer.CreateCredential(ctx, issued.Challenge)
	require.NoError(t, err)
	header, err := mpp.FormatCredential(credential)
	require.NoError(t, err)
	return header, credential.Challenge.ID
}

func submit(payments *server.Mpp, params server.ChargeParams, header string) (*server.ChargeResult, error) {
	params.Authorization = header
	return payments.Charge(context.Background(), params)
}

// recordKey is mppx's charge record key for a Credential.
func recordKey(challengeID, spt string) string {
	sum := sha256.Sum256([]byte(challengeID + ":" + spt))
	return "mppx:stripe:charge:0x" + hex.EncodeToString(sum[:])
}

// requireUnknown checks err is payment-outcome-unknown and returns its
// Retry-After seconds, or -1 for none.
func requireUnknown(t *testing.T, err error) int64 {
	t.Helper()
	require.Error(t, err)
	require.True(t, errors.Is(err, mpp.ErrorTypePaymentOutcomeUnknown), "err = %v", err)
	var pe *mpp.PaymentError
	require.True(t, errors.As(err, &pe))
	if seconds, ok := pe.RetryAfter(); ok {
		return seconds
	}
	return -1
}

func requireReceipt(t *testing.T, result *server.ChargeResult, err error) {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, result.Receipt)
	assert.Equal(t, "pi_123", result.Receipt.Reference)
}

func TestChargeRecoversAfterNoResponse(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	payments := recoveryServer(t, fake, nil)
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")

	fake.script(reply{drop: true})
	_, err := submit(payments, params, header)
	assert.Equal(t, int64(2), requireUnknown(t, err), "Retry-After")

	fake.script(succeeded(true))
	result, err := submit(payments, params, header)
	requireReceipt(t, result, err)

	// A later copy is a replay, refused without calling Stripe.
	_, err = submit(payments, params, header)
	require.Error(t, err)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
	assert.Contains(t, err.Error(), "Payment has already been processed")
	assert.Len(t, fake.recorded(http.MethodPost), 2)
}

func TestChargeKeepsProcessingPaymentIntentUnknownUntilItSucceeds(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	payments := recoveryServer(t, fake, nil)
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")

	fake.script(intentStatus("processing", false))
	_, err := submit(payments, params, header)
	assert.Equal(t, int64(2), requireUnknown(t, err))

	// The pending PaymentIntent is known, so it is read, not created again.
	fake.scriptRetrieve(intentStatus("processing", false))
	_, err = submit(payments, params, header)
	assert.Equal(t, int64(2), requireUnknown(t, err))

	// A failed read leaves it pending.
	fake.scriptRetrieve(reply{status: http.StatusInternalServerError, body: `{}`})
	_, err = submit(payments, params, header)
	assert.Equal(t, int64(2), requireUnknown(t, err))

	fake.scriptRetrieve(succeeded(false))
	result, err := submit(payments, params, header)
	requireReceipt(t, result, err)
	assert.Len(t, fake.recorded(http.MethodPost), 1)
	retrieves := fake.recorded(http.MethodGet)
	require.Len(t, retrieves, 3)
	assert.Equal(t, "/v1/payment_intents/pi_123", retrieves[0].path)
}

func TestChargeRereadsReplayedProcessingPaymentIntent(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	payments := recoveryServer(t, fake, nil)
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")

	fake.script(reply{drop: true})
	_, err := submit(payments, params, header)
	requireUnknown(t, err)

	fake.script(intentStatus("processing", true))
	fake.scriptRetrieve(succeeded(false))
	result, err := submit(payments, params, header)
	requireReceipt(t, result, err)
}

func TestChargeServesFreshSuccessAfterUnknownOutcomeOnce(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	payments := recoveryServer(t, fake, nil)
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")

	fake.script(reply{status: http.StatusInternalServerError, body: `{"error":{"type":"api_error"}}`})
	_, err := submit(payments, params, header)
	requireUnknown(t, err)

	fake.script(succeeded(false))
	result, err := submit(payments, params, header)
	requireReceipt(t, result, err)

	_, err = submit(payments, params, header)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
}

func TestChargeAnswersReplayedServerErrorWithoutRetryAfter(t *testing.T) {
	t.Parallel()
	serverError := reply{status: http.StatusInternalServerError, body: `{"error":{"type":"api_error"}}`}
	replayedError := serverError
	replayedError.replayed = true

	t.Run("pending charge stays pending", func(t *testing.T) {
		t.Parallel()
		fake := newScriptedStripe(t)
		payments := recoveryServer(t, fake, nil)
		params := server.ChargeParams{Amount: "1.00"}
		header, _ := credentialFor(t, payments, params, "spt_123")
		fake.script(serverError, replayedError, succeeded(true))
		_, err := submit(payments, params, header)
		assert.Equal(t, int64(2), requireUnknown(t, err))
		_, err = submit(payments, params, header)
		assert.Equal(t, int64(-1), requireUnknown(t, err), "no Retry-After")
		result, err := submit(payments, params, header)
		requireReceipt(t, result, err)
	})

	t.Run("own record is dropped", func(t *testing.T) {
		t.Parallel()
		fake := newScriptedStripe(t)
		payments := recoveryServer(t, fake, nil)
		params := server.ChargeParams{Amount: "1.00"}
		header, _ := credentialFor(t, payments, params, "spt_123")
		fake.script(replayedError, replayedError)
		_, err := submit(payments, params, header)
		assert.Equal(t, int64(-1), requireUnknown(t, err))
		// No pending record: the copy reserves the charge again.
		_, err = submit(payments, params, header)
		assert.Equal(t, int64(-1), requireUnknown(t, err))
		assert.Len(t, fake.recorded(http.MethodPost), 2)
	})
}

func TestChargeRecoversOnAnotherInstanceSharingTheStore(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	store := tempo.NewMemoryStore()
	first := recoveryServer(t, fake, func(c *stripecharge.Config) { c.Store = store })
	second := recoveryServer(t, fake, func(c *stripecharge.Config) { c.Store = store })
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, first, params, "spt_123")

	fake.script(reply{drop: true}, succeeded(true))
	_, err := submit(first, params, header)
	requireUnknown(t, err)
	result, err := submit(second, params, header)
	requireReceipt(t, result, err)
}

func TestChargeRejectsReplayThisServerNeverLeftPending(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	payments := recoveryServer(t, fake, nil)
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")

	// Another instance with its own store charged it.
	fake.script(succeeded(true), succeeded(true))
	_, err := submit(payments, params, header)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
	assert.Contains(t, err.Error(), "Payment has already been processed")
	// The reservation was released, so a copy reaches Stripe again.
	_, err = submit(payments, params, header)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
	assert.Len(t, fake.recorded(http.MethodPost), 2)
}

func TestChargeRefusesCopyWhileInFlight(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var creates int
	var mu sync.Mutex
	stripeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		creates++
		mu.Unlock()
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"pi_123","status":"succeeded"}`))
	}))
	t.Cleanup(stripeServer.Close)
	method, err := stripecharge.New(stripecharge.Config{Store: tempo.NewMemoryStore(), APIBase: stripeServer.URL, Currency: "usd", Decimals: 2, NetworkID: "profile_123", SecretKey: stripeKey})
	require.NoError(t, err)
	payments := newServer(t, method, realm, hmacSecret)
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")

	done := make(chan error, 1)
	go func() {
		_, err := submit(payments, params, header)
		done <- err
	}()
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return creates == 1
	}, 5*time.Second, 5*time.Millisecond)
	_, err = submit(payments, params, header)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
	assert.Contains(t, err.Error(), "Payment is already being processed")
	close(release)
	require.NoError(t, <-done)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, creates)
}

func TestChargeKeepsPendingWhenRetryIsRefusedForItsOwnReasons(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	payments := recoveryServer(t, fake, nil)
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")

	fake.script(
		reply{drop: true},
		reply{status: http.StatusTooManyRequests, body: `{"error":{"type":"invalid_request_error","code":"rate_limit"}}`},
		succeeded(true),
	)
	_, err := submit(payments, params, header)
	requireUnknown(t, err)
	_, err = submit(payments, params, header)
	assert.False(t, errors.Is(err, mpp.ErrVerification), "an unknown outcome is no refusal: %v", err)
	requireUnknown(t, err)
	result, err := submit(payments, params, header)
	requireReceipt(t, result, err)
}

func TestChargeSettlesPendingChargeOnRefusal(t *testing.T) {
	t.Parallel()
	declined := reply{status: http.StatusPaymentRequired, body: `{"error":{"type":"card_error","code":"card_declined"}}`}
	for _, test := range []struct {
		name  string
		reply reply
	}{
		{name: "replayed refusal", reply: func() reply { r := declined; r.replayed = true; return r }()},
		{name: "fresh 402", reply: declined},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fake := newScriptedStripe(t)
			payments := recoveryServer(t, fake, nil)
			params := server.ChargeParams{Amount: "1.00"}
			header, _ := credentialFor(t, payments, params, "spt_123")
			fake.script(reply{drop: true}, test.reply, declined)
			_, err := submit(payments, params, header)
			requireUnknown(t, err)
			_, err = submit(payments, params, header)
			assert.True(t, errors.Is(err, mpp.ErrorTypeVerificationFailed), "err = %v", err)
			assert.Equal(t, "stripe.card_declined", mpp.ErrorCode(err))
			// The record was released: a copy is charged as new.
			_, err = submit(payments, params, header)
			assert.Equal(t, "stripe.card_declined", mpp.ErrorCode(err))
			assert.Len(t, fake.recorded(http.MethodPost), 3)
		})
	}
}

func TestChargeKeepsPendingChargeOnItsConnectAccount(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	var mu sync.Mutex
	account := "acct_1"
	payments := recoveryServer(t, fake, func(c *stripecharge.Config) {
		c.ResolveConnect = func(context.Context, *mpp.Credential, stripe.ChargeRequest) (*stripecharge.ConnectSettlement, error) {
			mu.Lock()
			defer mu.Unlock()
			return &stripecharge.ConnectSettlement{StripeAccount: account}, nil
		}
	})
	route := func(to string) {
		mu.Lock()
		defer mu.Unlock()
		account = to
	}
	params := server.ChargeParams{Amount: "1.00"}

	t.Run("not sent to another account", func(t *testing.T) {
		route("acct_1")
		header, _ := credentialFor(t, payments, params, "spt_a")
		fake.script(reply{drop: true})
		_, err := submit(payments, params, header)
		requireUnknown(t, err)
		route("acct_2")
		_, err = submit(payments, params, header)
		requireUnknown(t, err)
		assert.Len(t, fake.recorded(http.MethodPost), 1, "nothing sent to acct_2")
		route("acct_1")
		fake.script(succeeded(true))
		result, err := submit(payments, params, header)
		requireReceipt(t, result, err)
		posts := fake.recorded(http.MethodPost)
		require.Len(t, posts, 2)
		assert.Equal(t, "acct_1", posts[1].headers.Get("Stripe-Account"))
	})

	t.Run("pending PaymentIntent read on its account", func(t *testing.T) {
		route("acct_1")
		header, _ := credentialFor(t, payments, params, "spt_b")
		fake.script(intentStatus("processing", false))
		_, err := submit(payments, params, header)
		requireUnknown(t, err)
		route("acct_2")
		fake.scriptRetrieve(succeeded(false))
		result, err := submit(payments, params, header)
		requireReceipt(t, result, err)
		retrieves := fake.recorded(http.MethodGet)
		require.Len(t, retrieves, 1)
		assert.Equal(t, "acct_1", retrieves[0].headers.Get("Stripe-Account"))
	})
}

func TestChargeOmitsRetryAfterWhenChallengeExpiresFirst(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	payments := recoveryServer(t, fake, nil)
	params := server.ChargeParams{Amount: "1.00", Expires: mpp.ExpiresIn(1500 * time.Millisecond)}
	header, _ := credentialFor(t, payments, params, "spt_123")
	fake.script(reply{drop: true})
	_, err := submit(payments, params, header)
	assert.Equal(t, int64(-1), requireUnknown(t, err))
}

func TestChargeKeepsEachCredentialToItsOwnRecord(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	payments := recoveryServer(t, fake, nil)
	params := server.ChargeParams{Amount: "1.00"}
	ctx := context.Background()
	issued, err := payments.Charge(ctx, params)
	require.NoError(t, err)
	fake.script(succeeded(false), succeeded(false))
	for _, spt := range []string{"spt_a", "spt_b"} {
		payer, err := stripeclient.New(stripeclient.Config{SPT: spt})
		require.NoError(t, err)
		credential, err := payer.CreateCredential(ctx, issued.Challenge)
		require.NoError(t, err)
		header, err := mpp.FormatCredential(credential)
		require.NoError(t, err)
		result, err := submit(payments, params, header)
		requireReceipt(t, result, err)
	}
}

// faultyStore wraps a MemoryStore and fails the Updates whose change its
// hook picks, after writing the change when the hook says it commits.
type faultyStore struct {
	*tempo.MemoryStore
	failUpdate func(change store.Change) (fail, commit bool)
}

func (s *faultyStore) Update(ctx context.Context, key string, fn store.UpdateFunc) (any, error) {
	var fail bool
	result, err := s.MemoryStore.Update(ctx, key, func(current string, ok bool) (store.Change, error) {
		change, err := fn(current, ok)
		if err != nil {
			return change, err
		}
		var commit bool
		if fail, commit = s.failUpdate(change); fail && !commit {
			return store.Change{}, nil
		}
		return change, nil
	})
	if fail {
		return nil, errors.New("store unavailable")
	}
	return result, err
}

// writes reports whether change writes a record of type recordType.
func writes(change store.Change, recordType string) bool {
	return change.Op == store.ChangeSet && strings.Contains(change.Value, `"type":"`+recordType+`"`)
}

func TestChargeDoesNotChargeWhenRecordCannotBeWritten(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	faulty := &faultyStore{MemoryStore: tempo.NewMemoryStore(), failUpdate: func(store.Change) (bool, bool) { return true, false }}
	payments := recoveryServer(t, fake, func(c *stripecharge.Config) { c.Store = faulty })
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")
	_, err := submit(payments, params, header)
	require.Error(t, err)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInternalPayment), "err = %v", err)
	assert.Empty(t, fake.recorded(http.MethodPost))
}

func TestChargeWithoutWritableStoreAnswersUnknownWithoutRetryAfter(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	faulty := &faultyStore{MemoryStore: tempo.NewMemoryStore(), failUpdate: func(change store.Change) (bool, bool) {
		return writes(change, "mppx:stripe:pending"), false
	}}
	payments := recoveryServer(t, fake, func(c *stripecharge.Config) { c.Store = faulty })
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")
	fake.script(reply{drop: true})
	_, err := submit(payments, params, header)
	assert.Equal(t, int64(-1), requireUnknown(t, err))
}

func TestChargeRecoversSuccessWhoseClaimFails(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		commit bool
	}{
		{name: "claim not stored"},
		{name: "claim stored but reported an error", commit: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fake := newScriptedStripe(t)
			// The claim's write fails once, after landing when commit is set.
			var failures int
			faulty := &faultyStore{MemoryStore: tempo.NewMemoryStore()}
			faulty.failUpdate = func(change store.Change) (bool, bool) {
				if writes(change, "mppx:stripe:served") && failures < 1 {
					failures++
					return true, test.commit
				}
				return false, false
			}
			payments := recoveryServer(t, fake, func(c *stripecharge.Config) { c.Store = faulty })
			params := server.ChargeParams{Amount: "1.00"}
			header, _ := credentialFor(t, payments, params, "spt_123")

			fake.script(reply{drop: true}, succeeded(true), succeeded(true))
			_, err := submit(payments, params, header)
			requireUnknown(t, err)
			// Recovering, the charge stays pending, so a copy can be sent at once.
			_, err = submit(payments, params, header)
			assert.Equal(t, int64(2), requireUnknown(t, err))
			if !test.commit {
				// The next copy gets Stripe's result again and is served.
				result, err := submit(payments, params, header)
				requireReceipt(t, result, err)
			}
			// A served record refuses any later copy.
			_, err = submit(payments, params, header)
			assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
		})
	}
}

func TestChargeDropsRecordOfRefusedCharge(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	store := tempo.NewMemoryStore()
	payments := recoveryServer(t, fake, func(c *stripecharge.Config) { c.Store = store })
	params := server.ChargeParams{Amount: "1.00"}
	header, challengeID := credentialFor(t, payments, params, "spt_123")
	fake.script(reply{status: http.StatusPaymentRequired, body: `{"error":{"type":"card_error","code":"card_declined"}}`})
	_, err := submit(payments, params, header)
	assert.Equal(t, "stripe.card_declined", mpp.ErrorCode(err))
	_, exists, err := store.Get(context.Background(), recordKey(challengeID, "spt_123"))
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestChargeGivesServedRecordAnExpiry(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	store := tempo.NewMemoryStore()
	payments := recoveryServer(t, fake, func(c *stripecharge.Config) { c.Store = store })
	params := server.ChargeParams{Amount: "1.00"}
	header, challengeID := credentialFor(t, payments, params, "spt_123")
	fake.script(succeeded(false))
	result, err := submit(payments, params, header)
	requireReceipt(t, result, err)
	value, exists, err := store.Get(context.Background(), recordKey(challengeID, "spt_123"))
	require.NoError(t, err)
	require.True(t, exists)
	assert.Contains(t, value, `"type":"mppx:stripe:served"`)
}

// seedRecord stores a charge record for the Credential before it is sent.
func seedRecord(t *testing.T, store *tempo.MemoryStore, challengeID, spt, record string) {
	t.Helper()
	require.NoError(t, store.Put(context.Background(), recordKey(challengeID, spt), record))
}

func TestChargeKeepsRecordWhoseAccountIsNotAString(t *testing.T) {
	t.Parallel()
	expires := time.Now().Add(time.Hour).UnixMilli()
	for name, record := range map[string][2]string{
		// The stored record, then what it is kept as.
		"pending charge": {
			`{"expires":%d,"paymentIntent":"pi_legacy","stripeAccount":["acct_1"],"type":"mppx:stripe:pending"}`,
			`{"expires":%d,"paymentIntent":"pi_legacy","stripeAccount":["acct_1"],"type":"mppx:stripe:pending"}`,
		},
		"lapsed reservation": {
			`{"expires":%d,"lease":1,"owner":"other","stripeAccount":7,"type":"mppx:stripe:reserved"}`,
			`{"expires":%d,"stripeAccount":7,"type":"mppx:stripe:pending"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := newScriptedStripe(t)
			store := tempo.NewMemoryStore()
			payments := recoveryServer(t, fake, func(c *stripecharge.Config) { c.Store = store })
			params := server.ChargeParams{Amount: "1.00"}
			header, challengeID := credentialFor(t, payments, params, "spt_123")
			seedRecord(t, store, challengeID, "spt_123", fmt.Sprintf(record[0], expires))

			_, err := submit(payments, params, header)
			assert.Equal(t, int64(-1), requireUnknown(t, err), "no Retry-After")
			assert.Empty(t, fake.recorded(http.MethodPost))
			assert.Empty(t, fake.recorded(http.MethodGet))
			value, _, err := store.Get(context.Background(), recordKey(challengeID, "spt_123"))
			require.NoError(t, err)
			assert.JSONEq(t, fmt.Sprintf(record[1], expires), value)
		})
	}
}

func TestChargeRecoversWithRecordedSDKIdentifier(t *testing.T) {
	t.Parallel()
	expires := time.Now().Add(time.Hour).UnixMilli()
	for _, test := range []struct {
		name   string
		record string
		// want is the mpp_sdk sent, or "" with own for this build's.
		want string
		own  bool
		// rebuilt is the sdk member the pending record keeps after an
		// unknown outcome, or "" for none.
		rebuilt string
	}{
		{
			name:    "pending charge from another SDK version",
			record:  fmt.Sprintf(`{"expires":%d,"sdk":"mppx/0.9.0","type":"mppx:stripe:pending"}`, expires),
			want:    "mppx/0.9.0",
			rebuilt: `"sdk":"mppx/0.9.0"`,
		},
		{
			name:    "empty identifier of an expired reservation",
			record:  fmt.Sprintf(`{"expires":%d,"lease":1,"owner":"other","sdk":"","type":"mppx:stripe:reserved"}`, expires),
			want:    "",
			rebuilt: `"sdk":""`,
		},
		{
			name:   "pending charge with no identifier",
			record: fmt.Sprintf(`{"expires":%d,"type":"mppx:stripe:pending"}`, expires),
			own:    true,
		},
		{
			name:   "malformed identifier",
			record: fmt.Sprintf(`{"expires":%d,"sdk":7,"type":"mppx:stripe:pending"}`, expires),
			own:    true,
		},
		{
			name:   "null identifier",
			record: fmt.Sprintf(`{"expires":%d,"sdk":null,"type":"mppx:stripe:pending"}`, expires),
			own:    true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fake := newScriptedStripe(t)
			store := tempo.NewMemoryStore()
			payments := recoveryServer(t, fake, func(c *stripecharge.Config) { c.Store = store })
			params := server.ChargeParams{Amount: "1.00"}
			header, challengeID := credentialFor(t, payments, params, "spt_123")
			seedRecord(t, store, challengeID, "spt_123", test.record)

			fake.script(reply{drop: true}, succeeded(true))
			_, err := submit(payments, params, header)
			requireUnknown(t, err)
			value, exists, err := store.Get(context.Background(), recordKey(challengeID, "spt_123"))
			require.NoError(t, err)
			require.True(t, exists)
			if test.rebuilt != "" {
				assert.Contains(t, value, test.rebuilt)
			} else {
				assert.NotContains(t, value, `"sdk"`)
			}
			result, err := submit(payments, params, header)
			requireReceipt(t, result, err)

			posts := fake.recorded(http.MethodPost)
			require.Len(t, posts, 2)
			for _, post := range posts {
				sdk, sent := post.form["metadata[mpp_sdk]"]
				require.True(t, sent)
				if test.own {
					assert.True(t, strings.HasPrefix(sdk[0], "mpp-go"), "mpp_sdk = %q", sdk[0])
				} else {
					assert.Equal(t, test.want, sdk[0])
				}
			}
		})
	}
}

func TestChargeRecordsSDKIdentifierItSends(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	store := tempo.NewMemoryStore()
	payments := recoveryServer(t, fake, func(c *stripecharge.Config) {
		c.Store = store
		c.Metadata = map[string]string{"mpp_sdk": "custom/1.0"}
	})
	params := server.ChargeParams{Amount: "1.00"}
	header, challengeID := credentialFor(t, payments, params, "spt_123")
	fake.script(reply{drop: true})
	_, err := submit(payments, params, header)
	requireUnknown(t, err)
	value, _, err := store.Get(context.Background(), recordKey(challengeID, "spt_123"))
	require.NoError(t, err)
	assert.Contains(t, value, `"sdk":"custom/1.0"`)
	assert.Contains(t, value, `"type":"mppx:stripe:pending"`)
}

func TestChargeRefusesIdempotencyConflictAsInFlight(t *testing.T) {
	t.Parallel()
	for _, conflict := range []reply{
		{status: http.StatusConflict, body: `{"error":{"type":"idempotency_error","message":"There is currently another in-progress request using this Stripe-Idempotency-Key"}}`},
		{status: http.StatusBadRequest, body: `{"error":{"type":"invalid_request_error","code":"idempotency_key_in_use","message":"Key in use"}}`},
	} {
		t.Run(strconv.Itoa(conflict.status), func(t *testing.T) {
			t.Parallel()
			fake := newScriptedStripe(t)
			payments := recoveryServer(t, fake, nil)
			params := server.ChargeParams{Amount: "1.00"}
			header, _ := credentialFor(t, payments, params, "spt_123")

			// Another request with the same idempotency key is in flight at
			// Stripe: this one made no charge and leaves no pending record.
			fake.script(conflict, succeeded(false))
			_, err := submit(payments, params, header)
			assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
			assert.Contains(t, err.Error(), "Payment is already being processed")
			result, err := submit(payments, params, header)
			requireReceipt(t, result, err)
			assert.Len(t, fake.recorded(http.MethodPost), 2)
		})
	}
}

func TestChargeKeepsPendingOnIdempotencyConflictWhenRecovering(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	payments := recoveryServer(t, fake, nil)
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")
	fake.script(
		reply{drop: true},
		reply{status: http.StatusConflict, body: `{"error":{"type":"idempotency_error"}}`},
		succeeded(true),
	)
	_, err := submit(payments, params, header)
	requireUnknown(t, err)
	_, err = submit(payments, params, header)
	requireUnknown(t, err)
	result, err := submit(payments, params, header)
	requireReceipt(t, result, err)
}

func TestChargeAnswersIdempotencyMismatchWhenRecoveringWithoutRetryAfter(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	payments := recoveryServer(t, fake, nil)
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")
	// The retry's parameters differ from the first create's, so Stripe
	// refuses it and would refuse every retry the same way.
	fake.script(
		reply{drop: true},
		reply{status: http.StatusBadRequest, body: `{"error":{"type":"idempotency_error","message":"Keys for idempotent requests can only be used with the same parameters they were first used with."}}`},
		succeeded(true),
	)
	_, err := submit(payments, params, header)
	assert.Equal(t, int64(2), requireUnknown(t, err), "Retry-After")
	_, err = submit(payments, params, header)
	assert.Equal(t, int64(-1), requireUnknown(t, err), "no Retry-After")
	// The charge stays pending, so a retry Stripe answers recovers it.
	result, err := submit(payments, params, header)
	requireReceipt(t, result, err)
}

func TestChargeRejectsDeclinedCredentialSentAgain(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	payments := recoveryServer(t, fake, nil)
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")
	decline := reply{status: http.StatusPaymentRequired, body: `{"error":{"type":"card_error","code":"card_declined"}}`}
	replayedDecline := decline
	replayedDecline.replayed = true
	fake.script(decline, replayedDecline)
	_, err := submit(payments, params, header)
	require.Error(t, err)
	assert.True(t, errors.Is(err, mpp.ErrorTypeVerificationFailed), "err = %v", err)
	var chargeErr *stripecharge.ChargeError
	require.ErrorAs(t, err, &chargeErr)
	assert.Equal(t, stripecharge.CodeCardDeclined, chargeErr.Code)
	// As in mppx, Stripe's replayed decline answers the earlier request: the
	// Credential is being used again.
	_, err = submit(payments, params, header)
	require.Error(t, err)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
	assert.Equal(t, "credential_replayed", mpp.ErrorCode(err))
	assert.Len(t, fake.recorded(http.MethodPost), 2)
}

func TestChargeWaitsOutLeaseWhenFreshClaimFails(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	var failures int
	faulty := &faultyStore{MemoryStore: tempo.NewMemoryStore()}
	faulty.failUpdate = func(change store.Change) (bool, bool) {
		if writes(change, "mppx:stripe:served") && failures < 1 {
			failures++
			return true, false
		}
		return false, false
	}
	payments := recoveryServer(t, fake, func(c *stripecharge.Config) { c.Store = faulty })
	params := server.ChargeParams{Amount: "1.00"}
	header, _ := credentialFor(t, payments, params, "spt_123")

	// The charge succeeded but its claim could not be written: the record
	// stays reserved, and a copy is recovered once the reservation's lease
	// runs out.
	fake.script(succeeded(false))
	_, err := submit(payments, params, header)
	assert.Equal(t, int64(90), requireUnknown(t, err), "Retry-After")
	_, err = submit(payments, params, header)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidChallenge), "err = %v", err)
	assert.Contains(t, err.Error(), "Payment is already being processed")
	assert.Len(t, fake.recorded(http.MethodPost), 1)
}

func TestChargeRefusesSPTThatCannotBeSent(t *testing.T) {
	t.Parallel()
	fake := newScriptedStripe(t)
	store := tempo.NewMemoryStore()
	payments := recoveryServer(t, fake, func(c *stripecharge.Config) { c.Store = store })
	params := server.ChargeParams{Amount: "1.00"}
	header, challengeID := credentialFor(t, payments, params, "spt_\x01")
	_, err := submit(payments, params, header)
	assert.True(t, errors.Is(err, mpp.ErrorTypeInvalidPayload), "err = %v", err)
	assert.Empty(t, fake.recorded(http.MethodPost))
	_, exists, err := store.Get(context.Background(), recordKey(challengeID, "spt_\x01"))
	require.NoError(t, err)
	assert.False(t, exists)
}
