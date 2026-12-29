package mpp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/tempoxyz/mpp-go/pkg/internal/authparam"
)

// maxHeaderPayload is the maximum accepted header payload size (16 KB).
const maxHeaderPayload = 16 * 1024

// maxAuthorizationPayload is the maximum accepted Authorization value size
// (64 KB). A credential echoes its challenge, whose request alone may reach
// maxHeaderPayload, so it needs room to expand during JSON and base64url
// encoding. This matches mppx.
const maxAuthorizationPayload = 64 * 1024

// boundAuthParams are the auth-params bound into the challenge ID (the id
// itself and the inputs of its HMAC). A legacy \uXXXX escape in one of them
// changes what the client echoes, so the server rejects the Credential.
// method is left out: ParseChallenge accepts only lowercase ASCII method
// names, which older servers never escaped, so "\uabcd" there is a plain
// quoted-pair spelling of "uabcd".
var boundAuthParams = map[string]bool{
	"id":      true,
	"realm":   true,
	"intent":  true,
	"request": true,
	"expires": true,
	"digest":  true,
	"opaque":  true,
	"header":  true,
}

// parseAuthParams reads the auth-param list of a Payment challenge (RFC 9110
// §11.2) with the shared tokenizer, stopping at the next challenge of the
// list. Names are lowercased, as they are case-insensitive. legacy reports
// whether the raw quoted value of an auth-param bound into the challenge ID
// held a legacy \uXXXX escape (see ErrLegacyUnicodeEscapedChallenge).
func parseAuthParams(s string) (params map[string]string, legacy bool, err error) {
	params = make(map[string]string)
	// Legacy challenges may contain unescaped quotes in the optional
	// description. Keep the value up to the quote and ignore the malformed,
	// non-semantic suffix.
	tolerate := func(p authparam.Param) bool { return strings.EqualFold(p.Name, "description") }
	err = authparam.Each(s, tolerate, func(p authparam.Param) error {
		name := strings.ToLower(p.Name)
		if _, exists := params[name]; exists {
			return fmt.Errorf("mpp: duplicate auth-param %q", p.Name)
		}
		params[name] = p.Value
		// Only auth-params bound into the challenge ID matter: description
		// and unknown extensions are not bound, so their legacy escapes
		// only change how they display.
		if p.Legacy && boundAuthParams[name] {
			legacy = true
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return params, legacy, nil
}

// SplitAuthenticate splits a potentially merged authentication header value into
// individual scheme values while preserving commas inside quoted auth-param values.
func SplitAuthenticate(header string) []string {
	return authparam.SplitChallenges(header)
}

// ParseChallenge parses a Payment challenge from a WWW-Authenticate header
// value. The value may list several challenges (RFC 9110 §11.6.1): as mppx,
// it parses the first Payment challenge and ignores the others.
func ParseChallenge(header string) (*Challenge, error) {
	header = strings.TrimSpace(header)
	if len(header) > maxHeaderPayload {
		return nil, fmt.Errorf("mpp: WWW-Authenticate header exceeds maximum size")
	}

	start := authparam.FindScheme(header, SchemePayment)
	if start < 0 {
		scheme, _, _ := strings.Cut(header, " ")
		return nil, fmt.Errorf("mpp: expected Payment scheme, got %q", scheme)
	}

	if !authparam.SchemeSeparatorOK(header, start) {
		return nil, fmt.Errorf("mpp: invalid Payment scheme separator")
	}

	params, legacy, err := parseAuthParams(header[start:])
	if err != nil {
		return nil, err
	}

	id := params["id"]
	// An empty realm is valid; only a missing one is rejected.
	realm, hasRealm := params["realm"]
	method := params["method"]
	intent := params["intent"]
	requestB64 := params["request"]

	if id == "" || !hasRealm || method == "" || intent == "" || requestB64 == "" {
		return nil, fmt.Errorf("mpp: missing required challenge fields (id, realm, method, intent, request)")
	}
	if !isMethodName(method) {
		return nil, fmt.Errorf("mpp: invalid challenge method %q", method)
	}

	request, err := B64Decode(requestB64)
	if err != nil {
		return nil, fmt.Errorf("mpp: invalid request field: %w", err)
	}
	if request == nil {
		// mppx requires the request to be a JSON object; null is not one.
		return nil, fmt.Errorf("mpp: invalid request field: must be a JSON object")
	}

	expires := params["expires"]
	if expires != "" {
		if _, err := ParseExpires(expires); err != nil {
			return nil, fmt.Errorf("mpp: invalid expires: %w", err)
		}
	}
	digest := params["digest"]
	if err := validateDigest(digest); err != nil {
		return nil, err
	}
	description := params["description"]
	rawHeader, hasHeader := params["header"]
	credentialHeader, err := parseReceivedCredentialHeader(rawHeader, hasHeader)
	if err != nil {
		return nil, err
	}

	var opaque map[string]string
	var preservedOpaque string
	if opaqueB64, ok := params["opaque"]; ok && opaqueB64 != "" {
		opaqueMap, err := B64Decode(opaqueB64)
		if err != nil {
			return nil, fmt.Errorf("mpp: invalid opaque field: %w", err)
		}
		opaque = make(map[string]string, len(opaqueMap))
		for k, v := range opaqueMap {
			opaque[k] = anyStr(v)
		}
		preservedOpaque = preservedOpaqueB64(opaque, opaqueB64)
	}

	return &Challenge{
		ID:          id,
		Method:      method,
		Intent:      intent,
		Request:     request,
		Realm:       realm,
		RequestB64:  requestB64,
		Digest:      digest,
		Expires:     expires,
		Description: description,
		Opaque:      opaque,
		Header:      credentialHeader,

		opaqueB64:           preservedOpaque,
		legacyUnicodeEscape: legacy,
	}, nil
}

// FormatChallenge formats c as a WWW-Authenticate header value, the inverse
// of ParseChallenge:
//
//	Payment id="...", realm="...", method="...", intent="...", request="..."
//
// It writes c.Realm, the realm the challenge ID binds. It rejects a nil
// challenge, values that cannot be safely represented in quoted auth-params,
// a credential header other than Authorization (never advertised) or
// Payment-Authorization (ErrUnsupportedCredentialHeader), empty required
// auth-params (id, method, intent, request), which would otherwise be
// omitted and yield a challenge ParseChallenge rejects, a method that is not a valid method name
// (lowercase ASCII letters), a RequestB64 that is not base64url-encoded JSON,
// a header over the size limit, and a challenge parsed with a legacy \uXXXX
// escape in an ID-bound auth-param (ErrLegacyUnicodeEscapedChallenge).
func FormatChallenge(c *Challenge) (string, error) {
	if c == nil {
		return "", fmt.Errorf("mpp: challenge is nil")
	}
	// Formatting would drop the escape and yield a header that reparses as
	// an ordinary, payable offer whose ID the server still rejects.
	if c.legacyUnicodeEscape {
		return "", ErrLegacyUnicodeEscapedChallenge
	}
	return formatAuthenticateStrict(c, c.Realm)
}

func formatAuthenticateStrict(c *Challenge, realm string) (string, error) {
	if _, err := parseAdvertisedCredentialHeader(c.Header); err != nil {
		return "", err
	}
	if err := validateDigest(c.Digest); err != nil {
		return "", err
	}
	return formatAuthenticate(c, realm, true)
}

func formatAuthenticate(c *Challenge, realm string, strict bool) (string, error) {
	var parts []string
	add := func(k, v string, required bool) error {
		// An empty realm is valid: the strict formatter writes it, as mppx
		// does.
		if v == "" && (!strict || k != "realm") {
			if strict && required {
				return fmt.Errorf("mpp: missing required %s auth-param", k)
			}
			return nil
		}
		if strict && strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("mpp: invalid %s auth-param: contains CR or LF", k)
		}
		// Parsers refuse a quoted value with any other control character
		// but HTAB, as mppx does, so never format one.
		if strict && authparam.HasQuotedControl(v) {
			return fmt.Errorf("mpp: invalid %s auth-param: contains control characters", k)
		}
		if strict && k != "description" && hasRuneAboveLatin1(v) {
			return fmt.Errorf("mpp: invalid %s auth-param: contains characters above U+00FF", k)
		}
		parts = append(parts, fmt.Sprintf(`%s="%s"`, k, escapeQuoted(v)))
		return nil
	}

	for _, param := range []struct {
		key      string
		value    string
		required bool
	}{
		{key: "id", value: c.ID, required: true},
		{key: "realm", value: realm, required: true},
		{key: "method", value: c.Method, required: true},
		{key: "intent", value: c.Intent, required: true},
	} {
		if err := add(param.key, param.value, param.required); err != nil {
			return "", err
		}
	}

	if strict && c.Method != "" && !isMethodName(c.Method) {
		return "", fmt.Errorf("mpp: invalid challenge method %q", c.Method)
	}

	reqB64 := c.RequestB64
	if strict && reqB64 != "" {
		request, err := B64Decode(reqB64)
		if err != nil {
			return "", fmt.Errorf("mpp: invalid challenge request: %w", err)
		}
		if request == nil {
			return "", fmt.Errorf("mpp: invalid challenge request: must be a JSON object")
		}
	}
	if reqB64 == "" {
		var err error
		reqB64, err = b64EncodeRequestWithError(c.Request)
		if err != nil {
			return "", fmt.Errorf("mpp: invalid challenge request: %w", err)
		}
	}
	for _, param := range []struct {
		key      string
		value    string
		required bool
	}{
		{key: "request", value: reqB64, required: true},
		{key: "digest", value: c.Digest},
		{key: "expires", value: c.Expires},
		{key: "description", value: c.Description},
		{key: "header", value: AdvertisedCredentialHeader(c.Header)},
	} {
		if err := add(param.key, param.value, param.required); err != nil {
			return "", err
		}
	}

	if strict && c.Expires != "" {
		if _, err := ParseExpires(c.Expires); err != nil {
			return "", fmt.Errorf("mpp: invalid expires: %w", err)
		}
	}

	if c.Opaque != nil {
		opaque, err := wireOpaque(c.Opaque, c.opaqueB64)
		if err != nil {
			return "", fmt.Errorf("mpp: invalid challenge opaque: %w", err)
		}
		if err := add("opaque", opaque, false); err != nil {
			return "", err
		}
	}

	header := SchemePayment + " " + strings.Join(parts, ", ")
	if len(header) > maxHeaderPayload {
		return "", fmt.Errorf("mpp: WWW-Authenticate header exceeds maximum size")
	}
	return header, nil
}

func b64EncodeRequest(request map[string]any) string {
	encoded, _ := b64EncodeRequestWithError(request)
	return encoded
}

func b64EncodeRequestWithError(request map[string]any) (string, error) {
	if request == nil {
		request = map[string]any{}
	}
	encoded, err := encodeCanonicalJSON(request)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(encoded), nil
}

func escapeQuoted(value string) string {
	// Strip CR, LF and the other control characters but HTAB unconditionally
	// so the non-strict formatAuthenticate can never emit a header value that
	// splits the HTTP response or that parsers refuse. FormatChallenge rejects
	// such values earlier with an error; this keeps the default path safe too.
	var builder strings.Builder
	for len(value) > 0 {
		r, size := utf8.DecodeRuneInString(value)
		if r == utf8.RuneError && size == 1 {
			builder.WriteByte(value[0])
			value = value[1:]
			continue
		}
		value = value[size:]
		if authparam.IsQuotedControl(r) {
			continue
		}
		switch r {
		case '\\':
			builder.WriteString(`\\`)
		case '"':
			builder.WriteString(`\"`)
		default:
			if r <= 0xff {
				builder.WriteRune(r)
				continue
			}
			// Only description gets here in strict mode. It is not bound into
			// the challenge ID, so it keeps mppx's \uXXXX escape: header values
			// must be ByteStrings, and parsers read it back as quoted-pairs
			// ("u2014"), which only changes how it displays.
			for _, unit := range utf16.Encode([]rune{r}) {
				fmt.Fprintf(&builder, `\u%04x`, unit)
			}
		}
	}
	return builder.String()
}

// hasRuneAboveLatin1 reports whether value holds a character above U+00FF.
// A quoted-string has no escape for such characters (a quoted-pair only
// quotes the next octet) and fetch-based peers read header values as Latin-1
// ByteStrings, so FormatChallenge rejects them in every auth-param but
// description rather than emit a value another SDK would read differently,
// which for realm and the other bound fields changes the challenge ID.
func hasRuneAboveLatin1(value string) bool {
	for len(value) > 0 {
		r, size := utf8.DecodeRuneInString(value)
		if r > 0xff && size > 1 {
			return true
		}
		value = value[size:]
	}
	return false
}

// ParseCredential parses a Payment credential from an Authorization header value.
//
// Expected format: Payment <base64url-json>
// The JSON payload contains: challenge (echo), payload, and optional source.
func ParseCredential(header string) (*Credential, error) {
	if len(header) > maxAuthorizationPayload {
		return nil, fmt.Errorf("mpp: Authorization header exceeds maximum size")
	}

	// The value must be exactly "Payment" 1*SP token, as mppx requires: a
	// comma-separated list of credentials or text after the token is
	// rejected. Callers that accept a merged header extract the Payment
	// credential first with FindPaymentAuthorizationStrict.
	header = strings.Trim(header, " \t")
	if header == "" {
		return nil, fmt.Errorf("mpp: expected Payment scheme")
	}

	// Errors never quote the value: without a space it is the token itself.
	scheme, rest, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, SchemePayment) {
		return nil, fmt.Errorf("mpp: expected Payment scheme")
	}

	b64 := strings.TrimLeft(rest, " ")
	if !isCredentialToken(b64) {
		return nil, fmt.Errorf("mpp: invalid credential: expected Payment scheme followed by a single base64url token")
	}
	data, err := B64Decode(b64)
	if err != nil {
		return nil, fmt.Errorf("mpp: invalid credential encoding: %w", err)
	}

	challengeRaw, ok := data["challenge"]
	if !ok {
		return nil, fmt.Errorf("mpp: credential missing required field: challenge")
	}
	challengeMap, ok := challengeRaw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("mpp: credential challenge must be an object")
	}

	payloadRaw, ok := data["payload"]
	if !ok {
		return nil, fmt.Errorf("mpp: credential missing required field: payload")
	}
	payload, ok := payloadRaw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("mpp: credential payload must be an object")
	}

	// The echoed fields are JSON strings, as mppx requires: any other JSON
	// type is rejected rather than stringified. A null optional field reads
	// as absent.
	for _, key := range []string{"id", "realm", "method", "intent", "request", "expires", "digest", "description"} {
		if value, ok := challengeMap[key]; ok && value != nil {
			if _, isString := value.(string); !isString {
				return nil, fmt.Errorf("mpp: credential challenge %s must be a string", key)
			}
		}
	}
	echo := ChallengeEcho{
		ID:      anyStr(challengeMap["id"]),
		Realm:   anyStr(challengeMap["realm"]),
		Method:  anyStr(challengeMap["method"]),
		Intent:  anyStr(challengeMap["intent"]),
		Request: anyStr(challengeMap["request"]),
		Expires: anyStr(challengeMap["expires"]),
		Digest:  anyStr(challengeMap["digest"]),
	}

	// A null header is absent, as for JSON challenges.
	rawHeader, hasHeader := challengeMap["header"]
	hasHeader = hasHeader && rawHeader != nil
	headerValue, isString := rawHeader.(string)
	if hasHeader && !isString {
		return nil, ErrUnsupportedCredentialHeader
	}
	credentialHeader, err := parseReceivedCredentialHeader(headerValue, hasHeader)
	if err != nil {
		return nil, err
	}
	echo.Header = credentialHeader
	if echo.ID == "" {
		return nil, fmt.Errorf("mpp: credential challenge missing required field: id")
	}
	if echo.Method == "" {
		return nil, fmt.Errorf("mpp: credential challenge missing required field: method")
	}
	if !isMethodName(echo.Method) {
		return nil, fmt.Errorf("mpp: invalid credential challenge method %q", echo.Method)
	}
	if echo.Intent == "" {
		return nil, fmt.Errorf("mpp: credential challenge missing required field: intent")
	}
	if echo.Request == "" {
		return nil, fmt.Errorf("mpp: credential challenge missing required field: request")
	}
	// realm is required, as in mppx: an empty realm is valid, but a missing
	// or null one is not.
	if realm, ok := challengeMap["realm"]; !ok || realm == nil {
		return nil, fmt.Errorf("mpp: credential challenge missing required field: realm")
	}

	if opaqueRaw, ok := challengeMap["opaque"]; ok {
		switch opaque := opaqueRaw.(type) {
		case string:
			decoded, err := B64Decode(opaque)
			if err != nil {
				return nil, fmt.Errorf("mpp: invalid credential opaque field: %w", err)
			}
			echo.Opaque = make(map[string]string, len(decoded))
			for key, value := range decoded {
				echo.Opaque[key] = anyStr(value)
			}
			echo.opaqueB64 = preservedOpaqueB64(echo.Opaque, opaque)
		case map[string]any:
			// Older mppx clients echoed opaque as an object of strings;
			// mppx still accepts that shape.
			echo.Opaque = make(map[string]string, len(opaque))
			for key, value := range opaque {
				s, isString := value.(string)
				if !isString {
					return nil, fmt.Errorf("mpp: credential challenge opaque must be a string")
				}
				echo.Opaque[key] = s
			}
		case nil:
		default:
			return nil, fmt.Errorf("mpp: credential challenge opaque must be a string")
		}
	}

	// The source is an optional string, as in mppx: a present source of any
	// other JSON type, null included, is rejected rather than stringified.
	var source string
	if sourceRaw, ok := data["source"]; ok {
		s, isString := sourceRaw.(string)
		if !isString {
			return nil, fmt.Errorf("mpp: credential source must be a string")
		}
		source = s
	}
	// The digest is checked last, so a refusal for it means every other
	// field of the credential is valid.
	if err := validateDigest(echo.Digest); err != nil {
		return nil, err
	}

	return &Credential{
		Challenge: echo,
		Payload:   payload,
		Source:    source,
	}, nil
}

// FormatCredential formats c as an Authorization (or Payment-Authorization)
// header value, the inverse of ParseCredential:
//
//	Payment <base64url-json>
//
// It returns an error for a nil credential, for a credential ParseCredential
// would reject because its challenge echo lacks id, method, intent or request,
// its method is not a valid method name, its advertised credential header is
// not a valid header name or its payload is nil (payload must be a JSON
// object), for values JSON cannot encode, and for a header over the size
// limit.
func FormatCredential(c *Credential) (string, error) {
	if err := validateCredential(c); err != nil {
		return "", err
	}
	header, err := formatAuthorization(c)
	if err != nil {
		return "", err
	}
	if len(header) > maxAuthorizationPayload {
		return "", fmt.Errorf("mpp: Authorization header exceeds maximum size")
	}
	return header, nil
}

// validateCredential rejects a credential ParseCredential would reject.
func validateCredential(c *Credential) error {
	if c == nil {
		return fmt.Errorf("mpp: credential is nil")
	}
	switch echo := c.Challenge; {
	case echo.ID == "":
		return fmt.Errorf("mpp: credential challenge missing required field: id")
	case echo.Method == "":
		return fmt.Errorf("mpp: credential challenge missing required field: method")
	case !isMethodName(echo.Method):
		return fmt.Errorf("mpp: invalid credential challenge method %q", echo.Method)
	case echo.Intent == "":
		return fmt.Errorf("mpp: credential challenge missing required field: intent")
	case echo.Request == "":
		return fmt.Errorf("mpp: credential challenge missing required field: request")
	}
	if _, err := parseAdvertisedCredentialHeader(c.Challenge.Header); err != nil {
		return err
	}
	if err := validateDigest(c.Challenge.Digest); err != nil {
		return err
	}
	if c.Payload == nil {
		return fmt.Errorf("mpp: credential payload must be an object")
	}
	return nil
}

func formatAuthorization(c *Credential) (string, error) {
	if c == nil {
		return "", fmt.Errorf("mpp: credential is nil")
	}
	challengeDict := map[string]any{
		"id":      c.Challenge.ID,
		"realm":   c.Challenge.Realm,
		"method":  c.Challenge.Method,
		"intent":  c.Challenge.Intent,
		"request": c.Challenge.Request,
	}
	if c.Challenge.Expires != "" {
		challengeDict["expires"] = c.Challenge.Expires
	}
	if c.Challenge.Digest != "" {
		challengeDict["digest"] = c.Challenge.Digest
	}
	if header := AdvertisedCredentialHeader(c.Challenge.Header); header != "" {
		challengeDict["header"] = header
	}
	if c.Challenge.Opaque != nil {
		if c.Challenge.opaqueB64 != "" && opaqueEncodes(c.Challenge.Opaque, c.Challenge.opaqueB64) {
			challengeDict["opaque"] = c.Challenge.opaqueB64
		} else if raw, ok := c.Challenge.Opaque["_raw"]; ok {
			challengeDict["opaque"] = raw
		} else {
			encoded, err := b64EncodeSortedStringMap(c.Challenge.Opaque)
			if err != nil {
				return "", err
			}
			challengeDict["opaque"] = encoded
		}
	}

	payload := map[string]any{
		"challenge": challengeDict,
		"payload":   c.Payload,
	}
	if c.Source != "" {
		payload["source"] = c.Source
	}

	encoded, err := encodeStableJSON(payload)
	if err != nil {
		return "", err
	}
	return SchemePayment + " " + base64.RawURLEncoding.EncodeToString(encoded), nil
}

// ParseReceipt parses a Payment-Receipt header value into a Receipt. It
// requires status "success", reference, method and an RFC 3339 timestamp, and
// keeps method-defined top-level fields in Receipt.Extensions.
//
// Expected format: <base64url-json>
func ParseReceipt(header string) (*Receipt, error) {
	header = strings.TrimSpace(header)
	if len(header) > maxHeaderPayload {
		return nil, fmt.Errorf("mpp: Payment-Receipt header exceeds maximum size")
	}

	data, err := B64Decode(header)
	if err != nil {
		return nil, fmt.Errorf("mpp: invalid receipt encoding: %w", err)
	}
	return receiptFromFields(data)
}

// receiptFromFields validates decoded Payment-Receipt JSON fields and maps
// them onto a Receipt.
func receiptFromFields(data map[string]any) (*Receipt, error) {
	status := anyStr(data["status"])
	if status == "" {
		return nil, fmt.Errorf("mpp: receipt missing status")
	}
	if status != "success" {
		return nil, fmt.Errorf("mpp: invalid receipt status: %q", status)
	}

	reference := anyStr(data["reference"])
	if reference == "" {
		return nil, fmt.Errorf("mpp: receipt missing reference")
	}

	// method and timestamp are required base receipt fields per
	// draft-ietf-httpauth-payment §5.3 and the canonical mppx Receipt schema.
	method := anyStr(data["method"])
	if method == "" {
		return nil, fmt.Errorf("mpp: receipt missing method")
	}
	if !isMethodName(method) {
		return nil, fmt.Errorf("mpp: invalid receipt method %q", method)
	}

	tsRaw := anyStr(data["timestamp"])
	if tsRaw == "" {
		return nil, fmt.Errorf("mpp: receipt missing timestamp")
	}
	ts, err := parseReceiptTimestamp(tsRaw)
	if err != nil {
		return nil, fmt.Errorf("mpp: invalid receipt timestamp: %w", err)
	}

	var externalID string
	var emptyExternalID bool
	if v, ok := data["externalId"]; ok {
		externalID = anyStr(v)
		// An explicitly empty externalId differs from an absent one: keep
		// it so formatting the receipt preserves the field, as mppx does.
		s, isString := v.(string)
		emptyExternalID = isString && s == ""
	}

	var subscriptionID string
	var emptySubscriptionID bool
	if v, ok := data["subscriptionId"]; ok {
		subscriptionID = anyStr(v)
		s, isString := v.(string)
		emptySubscriptionID = isString && s == ""
	}

	var fundingCurrency string
	if v, ok := data["fundingCurrency"]; ok {
		fundingCurrency = anyStr(v)
	}

	// Preserve method-defined top-level extension fields. Payment method
	// specifications MAY define additional receipt fields (draft-ietf-httpauth-payment
	// §5.3); the canonical mppx schema keeps them across a parse/format round trip
	// rather than dropping them. Everything outside the known base keys is retained.
	var extensions map[string]any
	for k, v := range data {
		if _, known := receiptBaseFields[k]; known || isEmptyReceiptExtra(k, v) {
			continue
		}
		if extensions == nil {
			extensions = make(map[string]any)
		}
		extensions[k] = v
	}

	return &Receipt{
		Status:              status,
		Timestamp:           ts,
		Reference:           reference,
		Method:              method,
		ExternalID:          externalID,
		SubscriptionID:      subscriptionID,
		FundingCurrency:     fundingCurrency,
		Extensions:          extensions,
		emptyExternalID:     emptyExternalID,
		emptySubscriptionID: emptySubscriptionID,
		rawTimestamp:        tsRaw,
	}, nil
}

// receiptBaseFields is the set of top-level Payment-Receipt keys the parser
// maps onto named Receipt fields. Any other top-level key is a method-defined
// extension and is preserved via Receipt.Extensions.
//
// fundingCurrency is a method-defined (Tempo) field: the parser fills
// Receipt.FundingCurrency and also keeps it in Extensions, so code that reads
// only Extensions round-trips it. When formatting, the named field wins.
var receiptBaseFields = map[string]struct{}{
	"status":         {},
	"timestamp":      {},
	"reference":      {},
	"method":         {},
	"externalId":     {},
	"subscriptionId": {},
}

// isEmptyReceiptExtra reports whether a top-level receipt field is an empty
// "extra" object, which receipts drop rather than keep as an extension.
// Emptiness is decided by JSON shape, so any value that encodes as {} (such as
// map[string]string{}, a named map type or json.RawMessage("{}")) is dropped
// when formatting, as ParseReceipt drops it, keeping parse/format stable.
func isEmptyReceiptExtra(key string, value any) bool {
	if key != "extra" {
		return false
	}
	if m, ok := value.(map[string]any); ok {
		return len(m) == 0
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		// Left in place so encoding reports the error.
		return false
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, encoded); err != nil {
		return false
	}
	return compact.String() == "{}"
}

// FormatReceiptWithError formats r as a Payment-Receipt header value, the
// inverse of ParseReceipt:
//
//	<base64url-json>
//
// It returns an error for a nil receipt, for a receipt ParseReceipt would
// reject because its status is not "success", its reference or method is
// missing, its method is not a valid method name or the encoded header exceeds
// the size limit, and for Extensions values JSON cannot encode.
func FormatReceiptWithError(r *Receipt) (string, error) {
	if r == nil {
		return "", fmt.Errorf("mpp: receipt is nil")
	}
	switch {
	case r.Status == "":
		return "", fmt.Errorf("mpp: receipt missing status")
	case r.Status != "success":
		return "", fmt.Errorf("mpp: invalid receipt status: %q", r.Status)
	case r.Reference == "":
		return "", fmt.Errorf("mpp: receipt missing reference")
	case r.Method == "":
		return "", fmt.Errorf("mpp: receipt missing method")
	case !isMethodName(r.Method):
		return "", fmt.Errorf("mpp: invalid receipt method %q", r.Method)
	}
	encoded, err := encodeStableJSON(receiptFields(r))
	if err != nil {
		return "", fmt.Errorf("mpp: encoding receipt: %w", err)
	}
	header := base64.RawURLEncoding.EncodeToString(encoded)
	if len(header) > maxHeaderPayload {
		return "", fmt.Errorf("mpp: Payment-Receipt header exceeds maximum size")
	}
	return header, nil
}

// receiptTimestamp returns the RFC 3339 timestamp a Payment-Receipt carries
// for r. A parsed receipt keeps the text it was given while Timestamp still
// holds that instant, as mppx keeps a method's timestamp string. Otherwise a
// whole second is written without a fraction ("2026-01-01T00:00:00Z") and
// any other instant with milliseconds ("2026-01-01T00:00:00.123Z"), the
// form of JavaScript's Date.toISOString that mppx methods use.
func receiptTimestamp(r *Receipt) string {
	if r.rawTimestamp != "" {
		if ts, err := parseReceiptTimestamp(r.rawTimestamp); err == nil && ts.Equal(r.Timestamp) {
			return r.rawTimestamp
		}
	}
	ts := r.Timestamp.UTC()
	if ts.Nanosecond() == 0 {
		return ts.Format("2006-01-02T15:04:05Z")
	}
	return ts.Format("2006-01-02T15:04:05.000Z")
}

// parseReceiptTimestamp parses a Payment-Receipt timestamp (RFC 3339).
func parseReceiptTimestamp(raw string) (time.Time, error) {
	ts, err := time.Parse(time.RFC3339Nano, strings.Replace(raw, "Z", "+00:00", 1))
	if err != nil {
		return time.Parse(time.RFC3339, raw)
	}
	return ts, nil
}

// receiptFields returns the canonical Payment-Receipt JSON fields of r.
func receiptFields(r *Receipt) map[string]any {
	data := map[string]any{
		"status":    r.Status,
		"timestamp": receiptTimestamp(r),
		"reference": r.Reference,
	}
	if r.Method != "" {
		data["method"] = r.Method
	}
	if r.ExternalID != "" || r.emptyExternalID {
		data["externalId"] = r.ExternalID
	}
	if r.SubscriptionID != "" || r.emptySubscriptionID {
		data["subscriptionId"] = r.SubscriptionID
	}
	if r.FundingCurrency != "" {
		data["fundingCurrency"] = r.FundingCurrency
	}
	// Re-emit method-defined extension fields at the top level, matching the
	// canonical wire shape. Base fields always win, so reserved keys are never
	// overwritten by an Extensions entry.
	for k, v := range r.Extensions {
		if _, reserved := receiptBaseFields[k]; reserved || isEmptyReceiptExtra(k, v) {
			continue
		}
		if _, set := data[k]; set {
			// A named field (fundingCurrency) wins over its Extensions copy.
			continue
		}
		data[k] = v
	}
	return data
}

// isCredentialToken reports whether value is one non-empty token: no
// whitespace or comma, so a second credential or trailing text is rejected
// here. Characters outside the base64url alphabet are left to B64Decode,
// which reports them as a base64.CorruptInputError.
func isCredentialToken(value string) bool {
	return value != "" && !strings.ContainsAny(value, " \t\r\n,")
}

// b64EncodeAny encodes a value as compact JSON then base64url without padding.
func b64EncodeAny(data map[string]any) string {
	b, _ := encodeStableJSON(data)
	return base64.RawURLEncoding.EncodeToString(b)
}

func isMethodName(value string) bool {
	for i := 0; i < len(value); i++ {
		ch := value[i]
		if ch < 'a' || ch > 'z' {
			return false
		}
	}
	return value != ""
}

// B64Decode decodes a base64url (no padding) string into a map. It rejects
// any character outside the base64url alphabet ([A-Za-z0-9_-]), including the
// CR and LF that encoding/base64 skips, as mppx does. JSON null decodes to a
// nil map.
//
// Numbers decode as json.Number rather than float64. The challenge ID is an
// HMAC over the re-encoded request, so a decode that cannot reproduce the
// bytes it was given cannot reproduce the ID either: float64 carries 53 bits
// of mantissa, and any JSON integer above 2^53 comes back rounded, making a
// challenge the server itself issued fail to verify.
func B64Decode(s string) (map[string]any, error) {
	if i := invalidBase64URLIndex(s); i >= 0 {
		// Wrap the error encoding/base64 itself reports, so callers can
		// still match it with errors.As.
		return nil, fmt.Errorf("base64 decode: %w", base64.CorruptInputError(i))
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("base64 decode: %w", err)
	}
	m, err := decodeJSONMap(raw)
	if err != nil {
		return nil, fmt.Errorf("json decode: %w", err)
	}
	return m, nil
}

// invalidBase64URLIndex returns the index of the first byte of s outside the
// base64url alphabet, or -1. encoding/base64 skips CR and LF while decoding,
// so they must be rejected before it runs.
func invalidBase64URLIndex(s string) int {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z') || ('0' <= c && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return i
	}
	return -1
}

func decodeJSONMap(raw []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var m map[string]any
	if err := decoder.Decode(&m); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing data")
	}
	return m, nil
}

// anyStr safely converts an any value to string.
func anyStr(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// validateDigest rejects a digest that is not an RFC 9530 "sha-256=" value,
// as mppx's Challenge schema does. An empty digest reads as absent.
func validateDigest(digest string) error {
	if digest != "" && !strings.HasPrefix(digest, "sha-256=") {
		return fmt.Errorf("mpp: invalid digest format")
	}
	return nil
}
