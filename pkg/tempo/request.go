package tempo

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	"github.com/tempoxyz/mpp-go/pkg/tempo/tempoparams"
)

// TODO(tempo-go): move the canonical Tempo charge request/credential schema and
// normalization helpers in this file into tempo-go so Go SDKs share one wire
// format implementation.

// ChargeMode declares which Tempo credential flow a challenge accepts. It is
// defined in the dependency-free tempoparams package so that pkg/server can
// use it without importing this package.
type ChargeMode = tempoparams.ChargeMode

const (
	// ChargeModePull allows clients to return a signed transaction credential.
	ChargeModePull = tempoparams.ChargeModePull
	// ChargeModePush allows clients to broadcast first and return a hash credential.
	ChargeModePush = tempoparams.ChargeModePush
)

// CredentialType identifies the Tempo credential payload shape.
type CredentialType string

const (
	// CredentialTypeTransaction carries a signed Tempo transaction.
	CredentialTypeTransaction CredentialType = "transaction"
	// CredentialTypeHash carries a submitted Tempo transaction hash.
	CredentialTypeHash CredentialType = "hash"
	// CredentialTypeProof carries a zero-amount proof signature.
	CredentialTypeProof CredentialType = "proof"
	// CredentialTypeZone carries a Zone withdrawal that settled the payment
	// on Tempo: the settlement transaction hash, the withdrawal's sender tag
	// and the Zone ID. It is a push payment.
	CredentialTypeZone CredentialType = "zone"
)

// Split is a canonical additional transfer nested under methodDetails.splits.
type Split struct {
	// Amount is the base-unit amount routed to this split recipient.
	Amount string
	// Memo is an optional split-specific Tempo memo.
	Memo string
	// Recipient is the split recipient address.
	Recipient string
}

// SplitParams are the human-friendly inputs used to build a canonical Split.
// It is defined in the dependency-free tempoparams package so that pkg/server
// can use it without importing this package.
type SplitParams = tempoparams.SplitParams

// Zones selects the Zones a charge accepts withdrawals from
// (methodDetails.zones). It is defined in the dependency-free tempoparams
// package so that pkg/server can use it without importing this package.
type Zones = tempoparams.Zones

// maxZoneID bounds Zone IDs, as mppx's isId: positive integers below
// 421700000, where the Zone chain ID ranges start. It repeats the bound of
// internal/zone.IsID, which imports this package.
const maxZoneID = 421_699_999

// validZoneID reports whether id is a valid Zone ID.
func validZoneID(id uint32) bool {
	return id > 0 && id <= maxZoneID
}

// MethodDetails holds Tempo-specific request fields nested under methodDetails.
type MethodDetails struct {
	// ChainID binds the charge to a specific Tempo chain when present.
	ChainID *int64
	// FeePayer enables the sponsored transaction flow.
	FeePayer bool
	// FeePayerURL is the remote fee-payer URL older servers put in
	// challenges. It still parses, but servers ignore it.
	//
	// Deprecated: the fee payer is configured on the server (the Tempo
	// method's Config.FeePayerURL or Config.HostedFeePayer), as in mppx.
	FeePayerURL string
	// Memo is the 32-byte hex Tempo memo the primary transfer must carry,
	// set by the server. When empty, clients attach an attribution memo,
	// which servers require of push (hash) credentials and accept but do
	// not require of pull (transaction) credentials. Servers accept only
	// pull credentials when it is set.
	Memo string
	// Splits lists any additional transfers included in the charge.
	Splits []Split
	// SupportedModes restricts which credential submission modes are allowed.
	SupportedModes []ChargeMode
	// Zones lists the Zones the payee accepts withdrawals from; nil when the
	// challenge accepts none.
	Zones *Zones
}

// ChargeRequest is the canonical Tempo request shape embedded in a Challenge.
type ChargeRequest struct {
	// Amount is the canonical base-unit amount.
	Amount string
	// Currency is the token contract address.
	Currency string
	// Recipient is the primary payee address.
	Recipient string
	// Description is a human-readable challenge description.
	Description string
	// ExternalID is application metadata echoed into receipts.
	ExternalID string
	// MethodDetails stores Tempo-specific extensions for the charge.
	MethodDetails MethodDetails
}

// ChargeRequestParams are the human-friendly inputs used to build a ChargeRequest.
type ChargeRequestParams struct {
	// Amount is the human-readable decimal amount.
	Amount string
	// Currency is the token contract address.
	Currency string
	// Recipient is the primary payee address.
	Recipient string
	// Decimals controls how Amount values are converted to base units.
	Decimals int
	// Description is copied into the challenge for display.
	Description string
	// ExternalID is opaque application metadata echoed into receipts.
	ExternalID string
	// ChainID binds the charge to a specific Tempo chain when set.
	ChainID int64
	// FeePayer enables the sponsored transaction flow.
	FeePayer bool
	// FeePayerURL puts a remote fee-payer URL in the challenge, which
	// servers ignore.
	//
	// Deprecated: the fee payer is configured on the server (the Tempo
	// method's Config.FeePayerURL or Config.HostedFeePayer), as in mppx.
	FeePayerURL string
	// Memo is an optional 32-byte hex Tempo memo the primary transfer must
	// carry, advertised as methodDetails.memo.
	Memo string
	// Splits lists any additional transfers included in the charge.
	Splits []SplitParams
	// SupportedModes restricts which credential submission modes are allowed.
	SupportedModes []ChargeMode
	// Zones lists the Zones the payee accepts withdrawals from; nil accepts
	// none. See Zones.
	Zones *Zones
}

// ChargeCredentialPayload is the Tempo-specific payload carried by a Credential.
type ChargeCredentialPayload struct {
	// Type selects the payload variant.
	Type CredentialType
	// Hash stores the submitted transaction hash for push flows.
	Hash string
	// Signature stores the raw transaction or proof signature.
	Signature string
	// SenderTag identifies a Zone withdrawal in the portal's
	// WithdrawalProcessed event on Tempo (zone credentials only).
	SenderTag string
	// ZoneID is the Zone the withdrawal left (zone credentials only).
	ZoneID uint32
}

// NormalizeChargeRequest validates request parameters and produces the canonical Tempo shape.
func NormalizeChargeRequest(params ChargeRequestParams) (ChargeRequest, error) {
	if params.Amount == "" {
		return ChargeRequest{}, fmt.Errorf("tempo: amount is required")
	}
	if params.Currency == "" {
		return ChargeRequest{}, fmt.Errorf("tempo: currency is required")
	}
	if params.Recipient == "" {
		return ChargeRequest{}, fmt.Errorf("tempo: recipient is required")
	}
	decimals := params.Decimals
	if decimals == 0 {
		decimals = DefaultDecimals
	}
	amount, err := parseDecimalAmount(params.Amount, decimals)
	if err != nil {
		return ChargeRequest{}, err
	}
	currency, err := parseAddress("currency", params.Currency)
	if err != nil {
		return ChargeRequest{}, err
	}
	recipient, err := parseAddress("recipient", params.Recipient)
	if err != nil {
		return ChargeRequest{}, err
	}
	if err := validateSupportedModes(params.SupportedModes); err != nil {
		return ChargeRequest{}, err
	}
	memo, err := normalizeMemo(params.Memo)
	if err != nil {
		return ChargeRequest{}, err
	}
	splits, err := normalizeSplits(params.Splits, decimals, amount)
	if err != nil {
		return ChargeRequest{}, err
	}
	zones, err := normalizeZones(params.Zones)
	if err != nil {
		return ChargeRequest{}, err
	}
	request := ChargeRequest{
		Amount:      amount.String(),
		Currency:    currency.String(),
		Recipient:   recipient.String(),
		Description: params.Description,
		ExternalID:  params.ExternalID,
		MethodDetails: MethodDetails{
			FeePayer:       params.FeePayer,
			FeePayerURL:    params.FeePayerURL,
			Memo:           memo,
			Splits:         splits,
			SupportedModes: append([]ChargeMode(nil), params.SupportedModes...),
			Zones:          zones,
		},
	}
	if params.ChainID != 0 {
		chainID := params.ChainID
		request.MethodDetails.ChainID = &chainID
	}
	return request, nil
}

// ParseChargeRequest parses a generic request map into the canonical Tempo shape.
func ParseChargeRequest(input map[string]any) (ChargeRequest, error) {
	request := ChargeRequest{
		Amount:      asString(input["amount"]),
		Currency:    asString(input["currency"]),
		Recipient:   asString(input["recipient"]),
		Description: asString(input["description"]),
		ExternalID:  asString(input["externalId"]),
	}
	if request.Amount == "" || request.Currency == "" || request.Recipient == "" {
		return ChargeRequest{}, fmt.Errorf("tempo: charge request requires amount, currency, and recipient")
	}
	amount, err := parseAtomicAmount(request.Amount)
	if err != nil {
		return ChargeRequest{}, err
	}
	request.Amount = amount.String()
	currency, err := parseAddress("currency", request.Currency)
	if err != nil {
		return ChargeRequest{}, err
	}
	request.Currency = currency.String()
	recipient, err := parseAddress("recipient", request.Recipient)
	if err != nil {
		return ChargeRequest{}, err
	}
	request.Recipient = recipient.String()
	var splitAmounts []mpp.Amount
	if raw, ok := input["methodDetails"].(map[string]any); ok {
		if chainID, ok, err := asInt64(raw["chainId"]); err != nil {
			return ChargeRequest{}, err
		} else if ok {
			request.MethodDetails.ChainID = &chainID
		}
		request.MethodDetails.FeePayer = asBool(raw["feePayer"])
		request.MethodDetails.FeePayerURL = asString(raw["feePayerUrl"])
		request.MethodDetails.Memo, err = normalizeMemo(asString(raw["memo"]))
		if err != nil {
			return ChargeRequest{}, err
		}
		request.MethodDetails.Splits, splitAmounts, err = parseSplits(raw["splits"])
		if err != nil {
			return ChargeRequest{}, err
		}
		request.MethodDetails.SupportedModes, err = parseModes(raw["supportedModes"])
		if err != nil {
			return ChargeRequest{}, err
		}
		request.MethodDetails.Zones, err = parseZones(raw["zones"])
		if err != nil {
			return ChargeRequest{}, err
		}
	}
	if err := validateSplitAmounts(amount, splitAmounts); err != nil {
		return ChargeRequest{}, err
	}
	return request, nil
}

// ParseChargeCredentialPayload parses a generic payload map into a Tempo payload.
func ParseChargeCredentialPayload(input map[string]any) (ChargeCredentialPayload, error) {
	typeValue := CredentialType(asString(input["type"]))
	switch typeValue {
	case CredentialTypeHash:
		hash, err := normalizeTransactionHash(asString(input["hash"]))
		if err != nil {
			return ChargeCredentialPayload{}, err
		}
		return ChargeCredentialPayload{Type: typeValue, Hash: hash}, nil
	case CredentialTypeTransaction:
		signature := asString(input["signature"])
		if signature == "" {
			return ChargeCredentialPayload{}, fmt.Errorf("tempo: transaction credential payload is missing signature")
		}
		return ChargeCredentialPayload{Type: typeValue, Signature: signature}, nil
	case CredentialTypeProof:
		signature := asString(input["signature"])
		if signature == "" {
			return ChargeCredentialPayload{}, fmt.Errorf("tempo: proof credential payload is missing signature")
		}
		return ChargeCredentialPayload{Type: typeValue, Signature: signature}, nil
	case CredentialTypeZone:
		hash, err := normalizeTransactionHash(asString(input["hash"]))
		if err != nil {
			return ChargeCredentialPayload{}, err
		}
		senderTag, err := normalizeBytes32(asString(input["senderTag"]))
		if err != nil {
			return ChargeCredentialPayload{}, fmt.Errorf("tempo: zone credential payload has an invalid senderTag")
		}
		zoneID, err := parseZoneID(input["zoneId"])
		if err != nil {
			return ChargeCredentialPayload{}, err
		}
		return ChargeCredentialPayload{Type: typeValue, Hash: hash, SenderTag: senderTag, ZoneID: zoneID}, nil
	default:
		return ChargeCredentialPayload{}, fmt.Errorf("tempo: unsupported credential payload type %q", typeValue)
	}
}

// Map converts a Tempo payload back into the generic Credential payload shape.
func (p ChargeCredentialPayload) Map() map[string]any {
	switch p.Type {
	case CredentialTypeHash:
		return map[string]any{"type": string(p.Type), "hash": p.Hash}
	case CredentialTypeProof:
		return map[string]any{"type": string(CredentialTypeProof), "signature": p.Signature}
	case CredentialTypeZone:
		return map[string]any{
			"type":      string(CredentialTypeZone),
			"hash":      p.Hash,
			"senderTag": p.SenderTag,
			"zoneId":    int64(p.ZoneID),
		}
	default:
		return map[string]any{"type": string(CredentialTypeTransaction), "signature": p.Signature}
	}
}

// Allows reports whether the request accepts the supplied credential type.
// Zone credentials are push payments: they need the push mode, and a Zone
// the request accepts (see ZoneAccepted).
func (r ChargeRequest) Allows(credentialType CredentialType) bool {
	if credentialType == CredentialTypeProof {
		return true
	}
	if len(r.MethodDetails.SupportedModes) == 0 {
		return true
	}
	for _, mode := range r.MethodDetails.SupportedModes {
		if mode == ChargeModePull && credentialType == CredentialTypeTransaction {
			return true
		}
		if mode == ChargeModePush && (credentialType == CredentialTypeHash || credentialType == CredentialTypeZone) {
			return true
		}
	}
	return false
}

// Map converts a ChargeRequest into the generic request map embedded in a Challenge.
func (r ChargeRequest) Map() map[string]any {
	request := map[string]any{
		"amount":    r.Amount,
		"currency":  r.Currency,
		"recipient": r.Recipient,
	}
	if r.Description != "" {
		request["description"] = r.Description
	}
	if r.ExternalID != "" {
		request["externalId"] = r.ExternalID
	}
	methodDetails := map[string]any{}
	if r.MethodDetails.ChainID != nil {
		methodDetails["chainId"] = *r.MethodDetails.ChainID
	}
	if r.MethodDetails.FeePayer {
		methodDetails["feePayer"] = true
	}
	if r.MethodDetails.FeePayerURL != "" {
		methodDetails["feePayerUrl"] = r.MethodDetails.FeePayerURL
	}
	if r.MethodDetails.Memo != "" {
		methodDetails["memo"] = r.MethodDetails.Memo
	}
	if len(r.MethodDetails.Splits) > 0 {
		splits := make([]map[string]any, 0, len(r.MethodDetails.Splits))
		for _, split := range r.MethodDetails.Splits {
			entry := map[string]any{
				"amount":    split.Amount,
				"recipient": split.Recipient,
			}
			if split.Memo != "" {
				entry["memo"] = split.Memo
			}
			splits = append(splits, entry)
		}
		methodDetails["splits"] = splits
	}
	if len(r.MethodDetails.SupportedModes) > 0 {
		modes := make([]string, 0, len(r.MethodDetails.SupportedModes))
		for _, mode := range r.MethodDetails.SupportedModes {
			modes = append(modes, string(mode))
		}
		methodDetails["supportedModes"] = modes
	}
	if zones := r.MethodDetails.Zones; zones != nil {
		if zones.Any {
			methodDetails["zones"] = true
		} else {
			methodDetails["zones"] = append([]uint32(nil), zones.IDs...)
		}
	}
	if len(methodDetails) > 0 {
		request["methodDetails"] = methodDetails
	}
	return request
}

// normalizeTransactionHash canonicalizes a transaction hash to 0x-prefixed
// lowercase hex. Nodes resolve `0xH`, `H` and mixed-case spellings to the
// same transaction, so the replay-protection key has to be derived from one
// canonical form rather than the string the client sent.
func normalizeTransactionHash(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("tempo: hash credential payload is missing hash")
	}
	if len(raw) >= 2 && raw[0] == '0' && (raw[1] == 'x' || raw[1] == 'X') {
		raw = raw[2:]
	}
	decoded, err := hex.DecodeString(raw)
	if err != nil || len(decoded) != common.HashLength {
		return "", fmt.Errorf("tempo: hash credential payload has an invalid transaction hash")
	}
	return common.BytesToHash(decoded).Hex(), nil
}

func asString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case fmt.Stringer:
		return typed.String()
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", value)
	}
}

func asBool(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return typed == "true"
	default:
		return false
	}
}

func asInt64(value any) (int64, bool, error) {
	switch typed := value.(type) {
	case int:
		return int64(typed), true, nil
	case int64:
		return typed, true, nil
	case float64:
		if typed != float64(int64(typed)) {
			return 0, false, fmt.Errorf("tempo: chainId must be an integer")
		}
		return int64(typed), true, nil
	case json.Number:
		// Decoded challenge JSON keeps numbers as json.Number (see
		// mpp.B64Decode), so this is the type every wire-parsed chainId has.
		if result, err := typed.Int64(); err == nil {
			return result, true, nil
		}
		// Match the float64 case: an integral value written with a fraction or
		// exponent (42431.0, 4.2431e4) is still that integer.
		float, err := typed.Float64()
		if err != nil || float != float64(int64(float)) {
			return 0, false, fmt.Errorf("tempo: invalid chainId %q", typed.String())
		}
		return int64(float), true, nil
	case string:
		if typed == "" {
			return 0, false, nil
		}
		result, err := strconv.ParseInt(typed, 10, 64)
		if err != nil {
			return 0, false, fmt.Errorf("tempo: invalid chainId %q", typed)
		}
		return result, true, nil
	default:
		return 0, false, nil
	}
}

func parseModes(value any) ([]ChargeMode, error) {
	rawModes, ok := value.([]any)
	if !ok {
		if rawStrings, ok := value.([]string); ok {
			modes := make([]ChargeMode, 0, len(rawStrings))
			for _, mode := range rawStrings {
				parsed := ChargeMode(mode)
				if !isSupportedMode(parsed) {
					return nil, fmt.Errorf("tempo: unsupported mode %q", mode)
				}
				modes = append(modes, parsed)
			}
			return modes, nil
		}
		return nil, nil
	}
	modes := make([]ChargeMode, 0, len(rawModes))
	for _, mode := range rawModes {
		if value := asString(mode); value != "" {
			parsed := ChargeMode(value)
			if !isSupportedMode(parsed) {
				return nil, fmt.Errorf("tempo: unsupported mode %q", value)
			}
			modes = append(modes, parsed)
		}
	}
	return modes, nil
}

func isSupportedMode(mode ChargeMode) bool {
	return mode == ChargeModePull || mode == ChargeModePush
}

func validateSupportedModes(modes []ChargeMode) error {
	for _, mode := range modes {
		if !isSupportedMode(mode) {
			return fmt.Errorf("tempo: unsupported mode %q", mode)
		}
	}
	return nil
}

func normalizeSplits(splits []SplitParams, decimals int, total mpp.Amount) ([]Split, error) {
	if len(splits) == 0 {
		return nil, nil
	}
	if len(splits) > 10 {
		return nil, fmt.Errorf("tempo: splits must contain at most 10 entries")
	}
	canonical := make([]Split, 0, len(splits))
	amounts := make([]mpp.Amount, 0, len(splits))
	for _, split := range splits {
		amount, err := parseDecimalAmount(split.Amount, decimals)
		if err != nil {
			return nil, err
		}
		recipient, err := parseAddress("split recipient", split.Recipient)
		if err != nil {
			return nil, err
		}
		memo, err := normalizeMemo(split.Memo)
		if err != nil {
			return nil, err
		}
		canonical = append(canonical, Split{Amount: amount.String(), Recipient: recipient.String(), Memo: memo})
		amounts = append(amounts, amount)
	}
	if err := validateSplitAmounts(total, amounts); err != nil {
		return nil, err
	}
	return canonical, nil
}

// parseSplits parses methodDetails.splits into canonical splits and their
// parsed amounts, in the same order.
func parseSplits(value any) ([]Split, []mpp.Amount, error) {
	if value == nil {
		return nil, nil, nil
	}
	var rawSplits []map[string]any
	switch typed := value.(type) {
	case []any:
		rawSplits = make([]map[string]any, 0, len(typed))
		for _, rawSplit := range typed {
			splitMap, ok := rawSplit.(map[string]any)
			if !ok {
				return nil, nil, fmt.Errorf("tempo: split must be an object")
			}
			rawSplits = append(rawSplits, splitMap)
		}
	case []map[string]any:
		rawSplits = typed
	default:
		return nil, nil, fmt.Errorf("tempo: splits must be an array")
	}
	if len(rawSplits) == 0 {
		return nil, nil, fmt.Errorf("tempo: splits must contain at least one entry")
	}
	if len(rawSplits) > 10 {
		return nil, nil, fmt.Errorf("tempo: splits must contain at most 10 entries")
	}
	splits := make([]Split, 0, len(rawSplits))
	amounts := make([]mpp.Amount, 0, len(rawSplits))
	for _, splitMap := range rawSplits {
		// Canonicalize like the total amount in ParseChargeRequest: the
		// string form is the amount's base-10 digits.
		amount, err := parseAtomicAmount(asString(splitMap["amount"]))
		if err != nil {
			return nil, nil, err
		}
		recipient, err := parseAddress("split recipient", asString(splitMap["recipient"]))
		if err != nil {
			return nil, nil, err
		}
		memo, err := normalizeMemo(asString(splitMap["memo"]))
		if err != nil {
			return nil, nil, err
		}
		splits = append(splits, Split{Amount: amount.String(), Recipient: recipient.String(), Memo: memo})
		amounts = append(amounts, amount)
	}
	return splits, amounts, nil
}

// validateSplitAmounts checks that every split amount is positive and that the
// splits sum to less than total, which leaves the primary transfer a positive
// remainder.
func validateSplitAmounts(total mpp.Amount, splits []mpp.Amount) error {
	if len(splits) == 0 {
		return nil
	}
	splitTotal := mpp.Amount{}
	for _, amount := range splits {
		if amount.Sign() <= 0 {
			return fmt.Errorf("tempo: split amounts must be positive")
		}
		var err error
		if splitTotal, err = splitTotal.Add(amount); err != nil {
			return err
		}
	}
	if splitTotal.Cmp(total) >= 0 {
		return fmt.Errorf("tempo: split total must be less than the total amount")
	}
	return nil
}

// parseAtomicAmount parses a wire amount of base units, ignoring surrounding
// space, and reports a Tempo error.
func parseAtomicAmount(value string) (mpp.Amount, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return mpp.Amount{}, fmt.Errorf("tempo: amount is required")
	}
	amount, err := mpp.ParseAtomic(value)
	if err != nil {
		return mpp.Amount{}, fmt.Errorf("tempo: invalid amount %q", value)
	}
	return amount, nil
}

// parseDecimalAmount parses a display-unit amount with the given decimals and
// reports a Tempo error.
func parseDecimalAmount(value string, decimals int) (mpp.Amount, error) {
	value = strings.TrimSpace(value)
	switch {
	case value == "":
		return mpp.Amount{}, fmt.Errorf("tempo: amount is required")
	case decimals < 0:
		return mpp.Amount{}, fmt.Errorf("tempo: decimals must be non-negative")
	case strings.HasPrefix(value, "-"):
		return mpp.Amount{}, fmt.Errorf("tempo: amount must be non-negative")
	}
	amount, err := mpp.ParseDecimal(value, decimals)
	switch {
	case errors.Is(err, mpp.ErrFractionalAmount):
		return mpp.Amount{}, fmt.Errorf("tempo: amount %q with %d decimals produces fractional base units", value, decimals)
	case err != nil:
		return mpp.Amount{}, fmt.Errorf("tempo: invalid amount %q", value)
	}
	return amount, nil
}

// parseAddress parses an address field, naming the field in the error.
func parseAddress(field, value string) (Address, error) {
	address, err := ParseAddress(value)
	if err != nil {
		return Address{}, fmt.Errorf("tempo: %s must be a 20-byte hex address", field)
	}
	return address, nil
}

func normalizeMemo(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	trimmed := strings.TrimPrefix(strings.ToLower(value), "0x")
	if len(trimmed) != 64 {
		return "", fmt.Errorf("tempo: memo must be exactly 32 bytes")
	}
	if _, err := hex.DecodeString(trimmed); err != nil {
		return "", fmt.Errorf("tempo: memo must be hex encoded")
	}
	return "0x" + trimmed, nil
}

// ZoneAccepted reports whether zones, a request's methodDetails.zones,
// accepts a withdrawal from the Zone zoneID.
func ZoneAccepted(zones *Zones, zoneID uint32) bool {
	if zones == nil || !validZoneID(zoneID) {
		return false
	}
	return zones.Any || slices.Contains(zones.IDs, zoneID)
}

// normalizeZones validates and copies a request's accepted Zones: Any, or a
// non-empty list of positive Zone IDs.
func normalizeZones(zones *Zones) (*Zones, error) {
	if zones == nil {
		return nil, nil
	}
	if zones.Any {
		if len(zones.IDs) > 0 {
			return nil, fmt.Errorf("tempo: zones must be either any Zone or a list of Zone IDs, not both")
		}
		return &Zones{Any: true}, nil
	}
	if len(zones.IDs) == 0 {
		return nil, fmt.Errorf("tempo: zones must accept any Zone or list at least one Zone ID")
	}
	for _, id := range zones.IDs {
		if !validZoneID(id) {
			return nil, fmt.Errorf("tempo: invalid Zone ID %d", id)
		}
	}
	return &Zones{IDs: append([]uint32(nil), zones.IDs...)}, nil
}

// parseZones parses methodDetails.zones: true, or a non-empty array of Zone
// IDs, as mppx's request schema.
func parseZones(value any) (*Zones, error) {
	switch typed := value.(type) {
	case nil:
		return nil, nil
	case bool:
		if !typed {
			return nil, fmt.Errorf("tempo: zones must be true or a list of Zone IDs")
		}
		return &Zones{Any: true}, nil
	case []uint32:
		return normalizeZones(&Zones{IDs: typed})
	case []any:
		if len(typed) == 0 {
			return nil, fmt.Errorf("tempo: zones must list at least one Zone ID")
		}
		ids := make([]uint32, 0, len(typed))
		for _, raw := range typed {
			id, err := parseZoneID(raw)
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		return &Zones{IDs: ids}, nil
	default:
		return nil, fmt.Errorf("tempo: zones must be true or a list of Zone IDs")
	}
}

// parseZoneID parses a Zone ID: an integer from 1 to maxZoneID.
func parseZoneID(value any) (uint32, error) {
	var id float64
	switch typed := value.(type) {
	case uint32:
		id = float64(typed)
	case int:
		id = float64(typed)
	case int64:
		id = float64(typed)
	case float64:
		id = typed
	case json.Number:
		parsed, err := typed.Float64()
		if err != nil {
			return 0, fmt.Errorf("tempo: invalid Zone ID %q", typed.String())
		}
		id = parsed
	default:
		return 0, fmt.Errorf("tempo: invalid Zone ID %v", value)
	}
	if id != math.Trunc(id) || id < 1 || id > maxZoneID {
		return 0, fmt.Errorf("tempo: invalid Zone ID %v", value)
	}
	return uint32(id), nil
}

// normalizeBytes32 canonicalizes 32 bytes of hex to 0x-prefixed lowercase.
func normalizeBytes32(raw string) (string, error) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(raw), "0x"), "0X")
	decoded, err := hex.DecodeString(trimmed)
	if err != nil || len(decoded) != common.HashLength {
		return "", fmt.Errorf("tempo: expected 32 bytes of hex")
	}
	return "0x" + hex.EncodeToString(decoded), nil
}
