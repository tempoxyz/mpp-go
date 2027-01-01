package chargeserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/store"
	"github.com/tempoxyz/mpp-go/pkg/stripe"
)

// DefaultAPIBase is the Stripe API origin PaymentIntents are created at.
const DefaultAPIBase = "https://api.stripe.com"

// defaultPaymentMethodTypes are the payment method types a Method accepts
// when Config.PaymentMethodTypes is empty.
var defaultPaymentMethodTypes = []string{"card"}

// defaultTimeout bounds a PaymentIntent request when Config.HTTPClient is nil.
const defaultTimeout = 30 * time.Second

// maxResponseBytes bounds the Stripe response body Verify reads.
const maxResponseBytes = 1 << 20

// metadataValueLimit is the longest metadata value, in characters, Verify
// sends in its analytics metadata. Stripe refuses longer values.
const metadataValueLimit = 500

// Config configures a Stripe charge Method.
type Config struct {
	// SecretKey is the Stripe secret API key PaymentIntents are created
	// with, such as sk_live_.... It is not the MPP server's HMAC secret key.
	SecretKey string
	// NetworkID is the seller's Stripe Business Network profile ID,
	// advertised in every Challenge.
	NetworkID string
	// PaymentMethodTypes lists the Stripe payment method types the seller
	// accepts. It defaults to ["card"].
	PaymentMethodTypes []string
	// Currency is the default three-letter ISO currency code, such as
	// "usd". ChargeParams.Currency overrides it.
	Currency string
	// Decimals is the number of decimal places charge amounts are given
	// in, for every route, including one whose ChargeParams.Currency
	// overrides Currency: use 0 and smallest-unit amounts to charge in
	// currencies with different scales. With Decimals 2, an Amount of "1.50" charges 150 cents; with
	// Decimals 0, amounts are already in the currency's smallest unit.
	Decimals int
	// Livemode, when set, advertises whether SecretKey's account is in live
	// mode, so a client in the other mode refuses to pay.
	Livemode *bool
	// Metadata is advertised in every Challenge's methodDetails.metadata,
	// attached to the client's Shared Payment Token and copied to each
	// PaymentIntent. Its externalId key is reserved: clients refuse
	// Challenges that carry it, so New rejects it.
	Metadata map[string]string
	// Connect settles every charge as a Stripe Connect charge. It is never
	// advertised in Challenges. ResolveConnect overrides it. New copies it,
	// so later changes to it do not affect the Method.
	Connect *ConnectSettlement
	// ResolveConnect, when set, returns the Connect settlement for each
	// verified Credential, or nil for none. An error fails verification.
	ResolveConnect func(ctx context.Context, credential *mpp.Credential, request stripe.ChargeRequest) (*ConnectSettlement, error)
	// APIBase overrides DefaultAPIBase, for tests and proxies.
	APIBase string
	// HTTPClient sends PaymentIntent requests. It defaults to a client with
	// a 30-second timeout.
	HTTPClient *http.Client
	// Store records each Credential's charge. A charge is reserved before it
	// is sent to Stripe, so a copy of the Credential sent meanwhile is
	// refused; if that write fails, Verify fails and Stripe is not called. A
	// charge whose outcome is unknown is recorded as pending and answered
	// with payment-outcome-unknown and Retry-After, and the same Credential
	// sent again gets Stripe's stored result for the first request and, once
	// the PaymentIntent succeeded, pays for that request once. Share one
	// Store across server instances so a retry can land on any of them. It
	// is an atomic store, as mppx's charge store: every built-in store
	// (store.MemoryStore, redisstore, sqlstore) is one. Records stop counting
	// a minute after the Challenge expires; a served record is written with
	// that expiry, a refused charge's record is deleted, and a pending record
	// that is never retried stays in a Store other than a store.MemoryStore
	// until that Store reclaims it. It is required, as in mppx: pass
	// store.NewMemoryStore() to accept records scoped to this process, such as
	// in tests and local development.
	Store store.AtomicStore
}

// ConnectSettlement are the server-side Stripe Connect parameters of a
// PaymentIntent. Empty strings and nil amounts are left out.
//
// See https://docs.stripe.com/connect/destination-charges.
type ConnectSettlement struct {
	// StripeAccount is the connected account the request is made as, sent
	// in the Stripe-Account header.
	StripeAccount string `json:"stripeAccount,omitempty"`
	// ApplicationFeeAmount is the platform's fee in the currency's smallest
	// unit. It must not exceed the charge amount.
	ApplicationFeeAmount *int64 `json:"applicationFeeAmount,omitempty"`
	// OnBehalfOf is the connected account that is the business of record.
	OnBehalfOf string `json:"onBehalfOf,omitempty"`
	// TransferData creates a destination transfer from the PaymentIntent.
	TransferData *TransferData `json:"transferData,omitempty"`
	// TransferGroup links related charges and transfers.
	TransferGroup string `json:"transferGroup,omitempty"`
}

// TransferData is a Stripe Connect destination transfer.
type TransferData struct {
	// Destination is the connected account receiving the transfer. It is
	// required.
	Destination string `json:"destination"`
	// Amount is the amount transferred in the currency's smallest unit; nil
	// transfers the charge amount less any application fee. It must not
	// exceed the charge amount.
	Amount *int64 `json:"amount,omitempty"`
}

// clone returns a deep copy of s, or nil for nil.
func (s *ConnectSettlement) clone() *ConnectSettlement {
	if s == nil {
		return nil
	}
	copied := *s
	if s.ApplicationFeeAmount != nil {
		fee := *s.ApplicationFeeAmount
		copied.ApplicationFeeAmount = &fee
	}
	if s.TransferData != nil {
		transfer := *s.TransferData
		if s.TransferData.Amount != nil {
			amount := *s.TransferData.Amount
			transfer.Amount = &amount
		}
		copied.TransferData = &transfer
	}
	return &copied
}

// Method is the Stripe charge server method.
type Method struct {
	intent             *Intent
	currency           string
	decimals           int
	livemode           *bool
	metadata           map[string]string
	networkID          string
	paymentMethodTypes []string
}

var (
	_ server.Method               = (*Method)(nil)
	_ server.ChargeRequestBuilder = (*Method)(nil)
	_ server.Intent               = (*Intent)(nil)
)

// New returns a Stripe charge Method. SecretKey, NetworkID and Store are
// required.
func New(config Config) (*Method, error) {
	if config.SecretKey == "" {
		return nil, errors.New("stripe charge: SecretKey is required")
	}
	if config.NetworkID == "" {
		return nil, errors.New("stripe charge: NetworkID is required")
	}
	if config.Decimals < 0 {
		return nil, errors.New("stripe charge: Decimals must not be negative")
	}
	if _, ok := config.Metadata["externalId"]; ok {
		return nil, errors.New("stripe charge: Metadata externalId is reserved; set the charge's ExternalID instead")
	}
	types := append([]string(nil), config.PaymentMethodTypes...)
	if len(types) == 0 {
		types = append([]string(nil), defaultPaymentMethodTypes...)
	}
	apiBase := strings.TrimRight(config.APIBase, "/")
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}
	httpClient := config.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTimeout}
	}
	if config.Store == nil {
		return nil, errors.New("stripe charge: a shared persistent Store is required; use store.NewMemoryStore() only for single-process development")
	}
	_, inMemory := config.Store.(*store.MemoryStore)
	var metadata map[string]string
	if config.Metadata != nil {
		metadata = make(map[string]string, len(config.Metadata))
		for key, value := range config.Metadata {
			metadata[key] = value
		}
	}
	return &Method{
		intent: &Intent{
			apiBase:        apiBase,
			connect:        config.Connect.clone(),
			httpClient:     httpClient,
			resolveConnect: config.ResolveConnect,
			secretKey:      config.SecretKey,
			store:          config.Store,
			inMemory:       inMemory,
		},
		currency:           config.Currency,
		decimals:           config.Decimals,
		livemode:           config.Livemode,
		metadata:           metadata,
		networkID:          config.NetworkID,
		paymentMethodTypes: types,
	}, nil
}

// Name returns "stripe".
func (m *Method) Name() string { return stripe.MethodName }

// Intents returns the charge intent.
func (m *Method) Intents() map[string]server.Intent {
	return map[string]server.Intent{stripe.IntentCharge: m.intent}
}

// BuildChargeRequest builds the request a Stripe charge Challenge carries:
// the amount in the currency's smallest unit and the configured Stripe
// fields under methodDetails. For an amount below Stripe's minimum charge
// for the currency (see stripe.MinimumChargeAmount), which Stripe would
// decline, it returns an error wrapping server.ErrOfferUnavailable, so a
// composed route leaves the Stripe offer out, as mppx's canOffer does.
func (m *Method) BuildChargeRequest(params server.ChargeParams) (map[string]any, error) {
	currency := params.Currency
	if currency == "" {
		currency = m.currency
	}
	request, err := stripe.NormalizeChargeRequest(stripe.ChargeRequestParams{
		Amount:             params.Amount,
		Currency:           currency,
		Decimals:           m.decimals,
		Description:        params.Description,
		ExternalID:         params.ExternalID,
		Livemode:           m.livemode,
		Metadata:           m.metadata,
		NetworkID:          m.networkID,
		PaymentMethodTypes: m.paymentMethodTypes,
		Recipient:          params.Recipient,
	})
	if err != nil {
		return nil, err
	}
	if minimum, ok := stripe.MinimumChargeAmount(currency); ok {
		amount, err := mpp.ParseAtomic(request["amount"].(string))
		if err != nil {
			return nil, err
		}
		// An amount beyond int64 is above every minimum.
		if units, fits := amount.Int64(); fits && units < minimum {
			return nil, fmt.Errorf("stripe: amount %s is below Stripe's minimum charge of %d for %s: %w", amount, minimum, strings.ToLower(currency), server.ErrOfferUnavailable)
		}
	}
	return request, nil
}

// Intent verifies Stripe charge Credentials by creating and confirming a
// PaymentIntent with their Shared Payment Token.
type Intent struct {
	apiBase        string
	connect        *ConnectSettlement
	httpClient     *http.Client
	resolveConnect func(ctx context.Context, credential *mpp.Credential, request stripe.ChargeRequest) (*ConnectSettlement, error)
	secretKey      string
	store          store.AtomicStore
	// inMemory is whether store is a store.MemoryStore, whose expired records
	// the Intent deletes itself.
	inMemory bool
}

// Name returns "charge".
func (i *Intent) Name() string { return stripe.IntentCharge }

// Verify charges the Credential's Shared Payment Token for request, the
// Challenge's verified request. It fails with invalid-payload for a missing
// spt or a source the Challenge does not bind, invalid-challenge when the
// Credential's externalId differs from the request's or Stripe replays its
// answer to an earlier request, and payment-action-required when the
// PaymentIntent needs the buyer's action.
//
// A failed charge is caused by a *ChargeError (reach it with errors.As) whose
// Code says why and whose Outcome says whether money may have moved. When
// Stripe refused the request or the PaymentIntent ended without a charge
// (OutcomeNotCharged), Verify fails with verification-failed whose problem
// code is the ChargeError's Code and whose detail is fixed, never Stripe's
// message or decline code. When the request may have charged
// (OutcomeUnknown: no response, a status other than a 4xx, or a PaymentIntent
// still processing), it fails with payment-outcome-unknown, so the client
// reconciles instead of paying again, and records the charge as pending in
// Config.Store: sending the same Credential again recovers Stripe's result
// and, once the PaymentIntent succeeded, pays for that request once.
func (i *Intent) Verify(ctx context.Context, credential *mpp.Credential, request map[string]any) (*mpp.Receipt, error) {
	payload, err := stripe.ParseCredentialPayload(credential.Payload)
	if err != nil {
		return nil, mpp.ErrInvalidPayload("Invalid credential payload: missing or malformed spt")
	}
	// A Stripe Credential names no payer: the SPT is the payment. Refuse a
	// source, which the Challenge does not bind, so a handler never reads a
	// buyer-chosen identity as the payer.
	if credential.Source != "" {
		return nil, mpp.ErrInvalidPayload("Invalid credential: a Stripe charge Credential carries no source")
	}
	charge, err := stripe.ParseChargeRequest(request)
	if err != nil {
		return nil, mpp.ErrVerificationFailed("invalid Stripe charge request").WithCause(err)
	}
	// The SPT is sent in the Idempotency-Key header: one net/http would refuse
	// to send must not reserve a record.
	if !validHeaderValue(payload.SPT) {
		return nil, mpp.ErrInvalidPayload("Invalid credential payload: missing or malformed spt")
	}
	if charge.ExternalID != nil && (payload.ExternalID == nil || *payload.ExternalID != *charge.ExternalID) {
		return nil, mpp.ErrInvalidChallenge(credential.Challenge.ID, "credential externalId does not match this route request")
	}

	settlement := i.connect
	if i.resolveConnect != nil {
		settlement, err = i.resolveConnect(ctx, credential, charge)
		if err != nil {
			var paymentErr *mpp.PaymentError
			if errors.As(err, &paymentErr) {
				return nil, err
			}
			return nil, mpp.ErrVerificationFailed("Stripe Connect settlement could not be resolved").WithCause(err)
		}
	}
	if err := validateSettlement(charge.Amount, settlement); err != nil {
		return nil, err
	}

	metadata := analyticsMetadata(credential.Challenge)
	for key, value := range charge.MethodDetails.Metadata {
		metadata[key] = value
	}
	var stripeAccount string
	if settlement != nil {
		stripeAccount = settlement.StripeAccount
	}
	// The same Credential always sends the same idempotency key, so sending it
	// again after an unknown outcome gets Stripe's stored result for the first
	// request instead of a new charge.
	challenge := credential.Challenge
	key := chargeKey(challenge.ID, payload.SPT)
	reserved, err := i.reserve(ctx, key, challenge.ID, challenge.Expires, stripeAccount, metadata["mpp_sdk"])
	if err != nil {
		return nil, err
	}
	// Once the charge may reach Stripe, its record is written even if the
	// request is canceled.
	storeCtx := context.WithoutCancel(ctx)
	// The reservation's owner, or none when recovering a charge an earlier
	// request left pending.
	owner := reserved.owner
	// A retry must send the create's parameters unchanged for Stripe to
	// replay its result, so a recovered charge sends the SDK identifier its
	// record holds, the one its create was first sent with.
	sentSDK := reserved.sdk
	if owner == "" && reserved.sdk != nil {
		metadata["mpp_sdk"] = *reserved.sdk
	}
	pending := func(err *ChargeError) error {
		return i.unsettled(storeCtx, key, reserved, stripeAccount, sentSDK, challenge, err)
	}
	release := func() { i.release(storeCtx, key, owner) }

	// Stripe keeps idempotency keys per account: on another account, sending
	// the charge again would make a new charge instead of returning the first
	// one's result. A pending charge stays pending until its Credential is
	// sent to the account it was first sent to.
	if owner == "" && reserved.paymentIntent == "" && reserved.stripeAccount != stripeAccount {
		return nil, pending(newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{}, nil))
	}
	var intent *paymentIntent
	if reserved.paymentIntent != "" {
		// A pending charge whose PaymentIntent is known is read from Stripe
		// directly, on the account recorded with it.
		status, err := i.retrievePaymentIntent(ctx, reserved.paymentIntent, reserved.stripeAccount)
		if err != nil {
			return nil, pending(statusError(reserved.paymentIntent, "processing", err))
		}
		intent = &paymentIntent{ID: reserved.paymentIntent, Status: status, replayed: true}
	} else {
		intent, err = i.createPaymentIntent(ctx, challenge.ID, payload.SPT, charge, metadata, settlement)
		if err != nil {
			var chargeErr *ChargeError
			if !errors.As(err, &chargeErr) {
				// Nothing was sent to Stripe.
				if owner != "" {
					release()
					return nil, err
				}
				return nil, pending(newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{}, err))
			}
			switch {
			case chargeErr.Stripe.Replayed && chargeErr.Stripe.StatusCode >= 500:
				// Stripe stored a 5xx for this idempotency key: sending the
				// Credential again replays it, so it is answered without
				// Retry-After, and a pending charge stays pending.
				if owner != "" {
					release()
				}
				return nil, chargeFailure(challenge.ID, chargeErr)
			case owner != "" && chargeErr.Stripe.Replayed:
				// As in mppx, an error Stripe replayed, such as a decline,
				// answered an earlier request that this server did not leave
				// pending: the Credential is being used again.
				release()
				return nil, mpp.ErrCredentialReplayed("Payment has already been processed")
			case owner != "" && idempotencyConflict(chargeErr.Stripe):
				// As in mppx, a 409 or idempotency error means another request
				// with this Credential's idempotency key is still in flight at
				// Stripe, so this one made no charge of its own.
				release()
				return nil, mpp.ErrCredentialReplayed("Payment is already being processed")
			case owner == "" && idempotencyMismatch(chargeErr.Stripe):
				// Recovering: Stripe refused the create because its parameters
				// differ from the earlier request's (such as PaymentIntent
				// options resolved again), so sending the Credential again
				// gets the same answer. The charge stays pending, and the
				// answer has no Retry-After.
				return nil, chargeFailure(challenge.ID, chargeErr)
			case chargeErr.Outcome == OutcomeUnknown:
				return nil, pending(chargeErr)
			case owner != "":
				release()
				return nil, chargeFailure(challenge.ID, chargeErr)
			case reserved.stripeAccount == stripeAccount && settles(chargeErr):
				// Recovering: this refusal settles the earlier request's
				// charge as not made.
				release()
				return nil, chargeFailure(challenge.ID, chargeErr)
			default:
				// Any other answer, such as a 429, says nothing about the
				// earlier request's charge, which stays pending. The refusal
				// is kept as text, not as a cause, so the answer never matches
				// mpp.ErrVerification.
				return nil, pending(newChargeError(CodeOutcomeUnknown, chargeErr.Stripe, errors.New(chargeErr.Error())))
			}
		}
	}
	// Stripe's stored result for an earlier request that this server did not
	// leave pending: the Credential is being used again. As in mppx, it is a
	// replayed Credential (invalid-challenge), which tells a client to stop
	// rather than pay the fresh Challenge it is answered with.
	if intent.replayed && owner != "" {
		release()
		return nil, mpp.ErrCredentialReplayed("Payment has already been processed")
	}
	// When recovering, a replayed status that may still change is read again
	// from Stripe, since a replay keeps returning the first response.
	status := intent.Status
	if intent.replayed && reserved.paymentIntent == "" && status != "succeeded" && !notChargedStatuses[status] {
		status, err = i.retrievePaymentIntent(ctx, intent.ID, stripeAccount)
		if err != nil {
			return nil, pending(statusError(intent.ID, intent.Status, err))
		}
	}
	switch status {
	case "succeeded":
	case "requires_action":
		release()
		return nil, mpp.ErrPaymentActionRequired("Stripe PaymentIntent requires action")
	default:
		code := CodeOutcomeUnknown
		if notChargedStatuses[status] {
			code = CodePaymentFailed
		}
		chargeErr := newChargeError(code, ChargeErrorDetails{
			StatusCode:    intent.statusCode,
			RequestID:     intent.requestID,
			PaymentIntent: intent.ID,
			Status:        status,
		}, nil)
		if chargeErr.Outcome == OutcomeUnknown {
			return nil, pending(chargeErr)
		}
		release()
		return nil, chargeFailure(challenge.ID, chargeErr)
	}
	if err := i.claim(storeCtx, key, reserved, intent.ID, challenge); err != nil {
		return nil, err
	}
	var options []mpp.ReceiptOption
	if charge.ExternalID != nil && *charge.ExternalID != "" {
		options = append(options, mpp.WithExternalID(*charge.ExternalID))
	}
	return mpp.Success(stripe.MethodName, intent.ID, options...), nil
}

type paymentIntent struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	replayed bool
	// statusCode and requestID are the HTTP status and Request-Id of
	// Stripe's response.
	statusCode int
	requestID  string
}

// createPaymentIntent creates and confirms a PaymentIntent with spt. The
// idempotency key binds the Challenge ID and spt, so retrying a Credential
// replays Stripe's first response instead of charging again. Once the request
// is sent, it fails with a *ChargeError; before, with a *mpp.PaymentError.
func (i *Intent) createPaymentIntent(
	ctx context.Context,
	challengeID string,
	spt string,
	charge stripe.ChargeRequest,
	metadata map[string]string,
	settlement *ConnectSettlement,
) (*paymentIntent, error) {
	form := url.Values{}
	form.Set("amount", charge.Amount)
	form.Set("automatic_payment_methods[allow_redirects]", "never")
	form.Set("automatic_payment_methods[enabled]", "true")
	form.Set("confirm", "true")
	form.Set("currency", charge.Currency)
	form.Set("shared_payment_granted_token", spt)
	for key, value := range metadata {
		form.Set("metadata["+key+"]", value)
	}
	if settlement != nil {
		if settlement.ApplicationFeeAmount != nil {
			form.Set("application_fee_amount", strconv.FormatInt(*settlement.ApplicationFeeAmount, 10))
		}
		if settlement.OnBehalfOf != "" {
			form.Set("on_behalf_of", settlement.OnBehalfOf)
		}
		if settlement.TransferData != nil {
			form.Set("transfer_data[destination]", settlement.TransferData.Destination)
			if settlement.TransferData.Amount != nil {
				form.Set("transfer_data[amount]", strconv.FormatInt(*settlement.TransferData.Amount, 10))
			}
		}
		if settlement.TransferGroup != "" {
			form.Set("transfer_group", settlement.TransferGroup)
		}
	}

	if settlement != nil && !validHeaderValue(settlement.StripeAccount) {
		// net/http would refuse to send it, so nothing is charged.
		return nil, mpp.ErrVerificationFailed("Stripe Connect stripeAccount is malformed.")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, i.apiBase+"/v1/payment_intents", strings.NewReader(form.Encode()))
	if err != nil {
		// Nothing was sent, so nothing was charged.
		return nil, mpp.ErrVerificationFailed("Stripe PaymentIntent failed").WithCause(err)
	}
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(i.secretKey+":")))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Idempotency-Key", "mpp_"+challengeID+"_"+spt)
	req.Header.Set("Stripe-Version", stripe.PreviewVersion)
	if settlement != nil && settlement.StripeAccount != "" {
		req.Header.Set("Stripe-Account", settlement.StripeAccount)
	}

	// After the request is sent, Stripe may have confirmed the PaymentIntent
	// even when no usable response arrives. Those failures are reported as
	// payment-outcome-unknown so the client reconciles instead of paying
	// again, as for an unconfirmed Tempo broadcast.
	resp, err := i.httpClient.Do(req)
	if err != nil {
		return nil, newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{}, err)
	}
	defer resp.Body.Close()
	requestID := resp.Header.Get("Request-Id")
	// https://docs.stripe.com/error-low-level#idempotency
	replayed := resp.Header.Get("Idempotent-Replayed") == "true"
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{
			StatusCode: resp.StatusCode,
			RequestID:  requestID,
			Replayed:   replayed,
		}, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		chargeErr := classifyStripeError(resp.StatusCode, requestID, body)
		chargeErr.Stripe.Replayed = replayed
		return nil, chargeErr
	}
	var intent paymentIntent
	if err := json.Unmarshal(body, &intent); err != nil || intent.ID == "" || intent.Status == "" {
		return nil, newChargeError(CodeOutcomeUnknown, ChargeErrorDetails{
			StatusCode: resp.StatusCode,
			RequestID:  requestID,
			Replayed:   replayed,
		}, errors.New("malformed Stripe PaymentIntent response"))
	}
	intent.replayed = replayed
	intent.statusCode = resp.StatusCode
	intent.requestID = requestID
	return &intent, nil
}

// ChargeErrorCode says why a Stripe charge failed.
type ChargeErrorCode string

const (
	// CodeCardDeclined means the card issuer or Stripe declined the payment
	// method (a Stripe card_error).
	CodeCardDeclined ChargeErrorCode = "stripe.card_declined"
	// CodeAmountTooSmall means the amount is below Stripe's minimum for the
	// payment method.
	CodeAmountTooSmall ChargeErrorCode = "stripe.amount_too_small"
	// CodeTokenRejected means Stripe refused the Shared Payment Token (unknown,
	// expired, used, revoked or outside its usage limits).
	CodeTokenRejected ChargeErrorCode = "stripe.token_rejected" //nolint:gosec // error code, not a credential
	// CodeRequestRejected means Stripe refused the request for another reason
	// (invalid request, authentication, permissions, rate limit).
	CodeRequestRejected ChargeErrorCode = "stripe.request_rejected"
	// CodePaymentFailed means the PaymentIntent ended without a charge
	// (requires_payment_method, requires_confirmation or canceled).
	CodePaymentFailed ChargeErrorCode = "stripe.payment_failed"
	// CodeOutcomeUnknown means the request may have charged: no response, an HTTP
	// status other than a 4xx, or a PaymentIntent in any other status, such
	// as processing or requires_capture.
	CodeOutcomeUnknown ChargeErrorCode = "stripe.outcome_unknown"
)

// chargeErrorReasons are the fixed, payer-safe reasons sent in the problem
// detail of each refused charge, as in mppx.
var chargeErrorReasons = map[ChargeErrorCode]string{
	CodeCardDeclined:    "Stripe declined the payment method",
	CodeAmountTooSmall:  "the amount is below the Stripe minimum for this payment method",
	CodeTokenRejected:   "Stripe rejected the shared payment token",
	CodeRequestRejected: "Stripe rejected the payment request",
	CodePaymentFailed:   "the Stripe payment did not succeed",
	CodeOutcomeUnknown:  "the Stripe payment outcome is unknown",
}

// ChargeOutcome says whether a failed Stripe charge may have moved money.
type ChargeOutcome string

const (
	// OutcomeNotCharged means Stripe definitively refused the request, or the
	// PaymentIntent ended without a charge.
	OutcomeNotCharged ChargeOutcome = "not_charged"
	// OutcomeUnknown means the request may have charged; reconcile it.
	OutcomeUnknown ChargeOutcome = "unknown"
)

// ChargeErrorDetails are Stripe's own fields for a failed charge, for server
// logs and Stripe support. They are never sent to the client.
type ChargeErrorDetails struct {
	// Type is Stripe's error type, such as card_error or
	// invalid_request_error.
	Type string
	// Code is Stripe's error code, such as card_declined or
	// amount_too_small.
	Code string
	// DeclineCode is the card issuer's decline reason. Do not show it to the
	// payer.
	DeclineCode string
	// Param is the request parameter the error is about, such as
	// shared_payment_granted_token.
	Param string
	// StatusCode is the HTTP status of Stripe's response, or 0 when none
	// arrived.
	StatusCode int
	// RequestID is Stripe's request ID (the Request-Id header).
	RequestID string
	// Replayed is whether Stripe replayed its stored answer to an earlier
	// request with the same idempotency key.
	Replayed bool
	// PaymentIntent is the ID of the PaymentIntent the request created or
	// replayed, when known.
	PaymentIntent string
	// Status is that PaymentIntent's status, when known.
	Status string
}

// ChargeError reports a Stripe charge whose PaymentIntent was refused or did
// not succeed, as mppx's StripeChargeError. It is the cause of the
// PaymentError Verify returns: reach it with errors.As. Its text and Stripe
// fields stay on the server.
type ChargeError struct {
	// Code says why the charge failed.
	Code ChargeErrorCode
	// Outcome says whether money may have moved: OutcomeUnknown exactly when
	// Code is CodeOutcomeUnknown.
	Outcome ChargeOutcome
	// Stripe holds Stripe's error and PaymentIntent fields.
	Stripe ChargeErrorDetails
	// Err is the underlying error, such as the transport error, when any.
	Err error
}

func newChargeError(code ChargeErrorCode, details ChargeErrorDetails, err error) *ChargeError {
	outcome := OutcomeNotCharged
	if code == CodeOutcomeUnknown {
		outcome = OutcomeUnknown
	}
	return &ChargeError{Code: code, Outcome: outcome, Stripe: details, Err: err}
}

func (e *ChargeError) Error() string {
	message := "stripe charge failed (" + string(e.Code) + ")"
	if e.Stripe.StatusCode != 0 {
		message += fmt.Sprintf(": HTTP %d", e.Stripe.StatusCode)
	}
	if e.Stripe.Type != "" || e.Stripe.Code != "" {
		message += " " + e.Stripe.Type + "/" + e.Stripe.Code
	}
	if e.Stripe.Status != "" {
		message += " PaymentIntent status " + e.Stripe.Status
	}
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	return message
}

// Unwrap returns the underlying error.
func (e *ChargeError) Unwrap() error {
	return e.Err
}

// Is reports whether target is mpp.ErrVerification for a charge Stripe did
// not make, so a refusal still matches errors.Is(err, mpp.ErrVerification)
// as it did before it carried a ChargeError.
func (e *ChargeError) Is(target error) bool {
	return target == mpp.ErrVerification && e.Outcome == OutcomeNotCharged
}

// notChargedStatuses are the PaymentIntent statuses that hold no charge. Any
// other status that is not succeeded (processing, requires_capture or one
// this code does not know) may still charge.
var notChargedStatuses = map[string]bool{
	"canceled":                true,
	"requires_confirmation":   true,
	"requires_payment_method": true,
}

// classifyStripeError classifies a non-2xx Stripe response from its
// structured error fields, never its message. Only a 4xx is a definitive
// refusal, and only when it is not an api_error and any PaymentIntent it
// carries holds no charge; a response without a readable error, any other
// status or a PaymentIntent that may still charge is CodeOutcomeUnknown.
// createPaymentIntent answers a 4xx idempotency conflict before classifying.
//
// See https://docs.stripe.com/error-low-level.
func classifyStripeError(status int, requestID string, body []byte) *ChargeError {
	var parsed struct {
		Error *struct {
			Type          string `json:"type"`
			Code          string `json:"code"`
			DeclineCode   string `json:"decline_code"`
			Param         string `json:"param"`
			PaymentIntent *struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"payment_intent"`
		} `json:"error"`
	}
	details := ChargeErrorDetails{StatusCode: status, RequestID: requestID}
	// Without a readable error, nothing shows the request was refused.
	if json.Unmarshal(body, &parsed) != nil || parsed.Error == nil {
		return newChargeError(CodeOutcomeUnknown, details, nil)
	}
	details.Type = parsed.Error.Type
	details.Code = parsed.Error.Code
	details.DeclineCode = parsed.Error.DeclineCode
	details.Param = parsed.Error.Param
	if parsed.Error.PaymentIntent != nil {
		details.PaymentIntent = parsed.Error.PaymentIntent.ID
		details.Status = parsed.Error.PaymentIntent.Status
	}
	// An idempotency conflict means an earlier request with this
	// Credential's idempotency key may still be charging it, so it is no
	// refusal.
	refused := status >= 400 && status < 500 && !idempotencyConflict(details) &&
		details.Type != "api_error" &&
		(details.Status == "" || notChargedStatuses[details.Status])
	var code ChargeErrorCode
	switch {
	case !refused:
		code = CodeOutcomeUnknown
	case details.Code == "amount_too_small":
		code = CodeAmountTooSmall
	case details.Type == "card_error":
		code = CodeCardDeclined
	case strings.Contains(details.Param, "shared_payment_granted_token"):
		code = CodeTokenRejected
	default:
		code = CodeRequestRejected
	}
	return newChargeError(code, details, nil)
}

// idempotencyConflict reports whether Stripe answered with an idempotency
// conflict: a 409, an idempotency_error or idempotency_key_in_use. A 5xx may
// come after Stripe confirmed the PaymentIntent, so it is never one.
func idempotencyConflict(details ChargeErrorDetails) bool {
	return details.StatusCode < 500 &&
		(details.StatusCode == http.StatusConflict ||
			details.Type == "idempotency_error" ||
			details.Code == "idempotency_key_in_use")
}

// idempotencyMismatch reports whether Stripe refused a request because its
// parameters differ from the earlier request with the same idempotency key:
// a 400 idempotency_error, as opposed to a request still in flight (a 409 or
// idempotency_key_in_use).
func idempotencyMismatch(details ChargeErrorDetails) bool {
	return details.StatusCode == http.StatusBadRequest &&
		details.Type == "idempotency_error" &&
		details.Code != "idempotency_key_in_use"
}

// validHeaderValue reports whether net/http sends value in a header: no
// control character other than a tab.
func validHeaderValue(value string) bool {
	for i := 0; i < len(value); i++ {
		if c := value[i]; (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

// chargeFailure is the error Verify returns for a failed charge: a
// verification-failed problem with the ChargeError's code and a fixed detail
// when Stripe did not charge, so the client may pay another way, or
// payment-outcome-unknown when Stripe may have charged, so the client does
// not pay again. Both are caused by err.
func chargeFailure(challengeID string, err *ChargeError) *mpp.PaymentError {
	if err.Outcome == OutcomeUnknown {
		return mpp.ErrPaymentOutcomeUnknown(challengeID).WithCause(err)
	}
	pe := mpp.ErrVerificationFailed("Payment verification failed: " + chargeErrorReasons[err.Code] + ".")
	pe.Code = string(err.Code)
	return pe.WithCause(err)
}

// validateSettlement checks settlement against the charge amount, with
// mppx's reasons.
func validateSettlement(amount string, settlement *ConnectSettlement) error {
	if settlement == nil {
		return nil
	}
	parsed, err := mpp.ParseAtomic(amount)
	paymentAmount, fits := parsed.Int64()
	if err != nil || !fits {
		return mpp.ErrVerificationFailed("Stripe amount must be a non-negative integer.")
	}
	if err := validateAmount(settlement.ApplicationFeeAmount, paymentAmount, "applicationFeeAmount"); err != nil {
		return err
	}
	if settlement.TransferData != nil {
		if settlement.TransferData.Destination == "" {
			return mpp.ErrVerificationFailed("Stripe Connect transferData.destination must be non-empty.")
		}
		if err := validateAmount(settlement.TransferData.Amount, paymentAmount, "transferData.amount"); err != nil {
			return err
		}
	}
	return nil
}

func validateAmount(value *int64, paymentAmount int64, name string) error {
	if value == nil {
		return nil
	}
	if *value < 0 {
		return mpp.ErrVerificationFailed("Stripe Connect " + name + " must be a non-negative integer.")
	}
	if *value > paymentAmount {
		return mpp.ErrVerificationFailed("Stripe Connect " + name + " must be less than or equal to the PaymentIntent amount.")
	}
	return nil
}

// analyticsMetadata identifies the PaymentIntent as an MPP payment, with the
// keys and 500-character values mppx sends.
func analyticsMetadata(challenge mpp.ChallengeEcho) map[string]string {
	metadata := map[string]string{
		"machine_payment":  "true",
		"mpp_challenge_id": challenge.ID,
		"mpp_sdk":          sdkIdentifier(),
	}
	if challenge.Intent != "" {
		metadata["mpp_intent"] = challenge.Intent
	}
	for key, value := range metadata {
		if runes := []rune(value); len(runes) > metadataValueLimit {
			metadata[key] = string(runes[:metadataValueLimit])
		}
	}
	return metadata
}

// sdkIdentifier names this SDK and its version, such as mpp-go/0.13.0, from
// the build's module information.
func sdkIdentifier() string {
	const module = "github.com/tempoxyz/mpp-go"
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "mpp-go"
	}
	version := ""
	if info.Main.Path == module {
		version = info.Main.Version
	}
	for _, dep := range info.Deps {
		if dep.Path == module {
			version = dep.Version
			if dep.Replace != nil && dep.Replace.Version != "" {
				version = dep.Replace.Version
			}
		}
	}
	version = strings.TrimPrefix(version, "v")
	if version == "" || version == "(devel)" {
		return "mpp-go"
	}
	return "mpp-go/" + version
}
