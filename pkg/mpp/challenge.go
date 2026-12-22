package mpp

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// Challenge represents a server-issued payment challenge sent via the
// WWW-Authenticate header.
type Challenge struct {
	ID          string         `json:"id"`
	Method      string         `json:"method"`
	Intent      string         `json:"intent"`
	Request     map[string]any `json:"request,omitempty"`
	Realm       string         `json:"realm"`
	RequestB64  string         `json:"requestB64,omitempty"`
	Digest      string         `json:"digest,omitempty"`
	Expires     string         `json:"expires,omitempty"`
	Description string         `json:"description,omitempty"`
	// Opaque is the decoded opaque auth-param: server-defined metadata that
	// clients echo unchanged. mppx calls it meta; set it with WithMeta.
	Opaque map[string]string `json:"opaque,omitempty"`
	// opaqueB64 keeps the issuer's encoded opaque parameter when it differs
	// from the canonical encoding of Opaque, so that formatting echoes it
	// unchanged.
	opaqueB64 string
	// Header is the HTTP field for the Payment credential. Empty means the
	// implicit default, Authorization. When set, it is advertised as the
	// challenge header parameter and bound into the challenge ID.
	Header string `json:"header,omitempty"`
	// legacyUnicodeEscape records that ParseChallenge read a legacy \uXXXX
	// escape in an ID-bound auth-param. It is not part of the wire form.
	legacyUnicodeEscape bool
}

// LegacyUnicodeEscape reports whether c was parsed from a header in which an
// auth-param bound into the challenge ID (not description or an unknown
// extension) held a \uXXXX escape. Servers on older SDK releases wrote
// characters above U+00FF that way; ParseChallenge reads it as an RFC 9110
// quoted-pair ("\u00e9" reads "u00e9"), so the parsed value differs from the
// one the ID binds and the server would reject a Credential for c. Clients
// refuse to pay such a challenge with ErrLegacyUnicodeEscapedChallenge.
func (c *Challenge) LegacyUnicodeEscape() bool {
	return c != nil && c.legacyUnicodeEscape
}

// ChallengeEcho is the subset of a Challenge echoed back in a Credential.
type ChallengeEcho struct {
	ID      string            `json:"id"`
	Realm   string            `json:"realm"`
	Method  string            `json:"method"`
	Intent  string            `json:"intent"`
	Request string            `json:"request,omitempty"`
	Expires string            `json:"expires,omitempty"`
	Digest  string            `json:"digest,omitempty"`
	Opaque  map[string]string `json:"opaque,omitempty"`
	Header  string            `json:"header,omitempty"`
	// opaqueB64 keeps the issuer's encoded opaque parameter when it differs
	// from the canonical encoding of Opaque.
	opaqueB64 string
}

// ChallengeOption configures optional fields when creating a new Challenge.
type ChallengeOption func(*challengeConfig)

type challengeConfig struct {
	expires     string
	digest      string
	description string
	opaque      map[string]string
	header      string
}

// WithExpires sets the expiration timestamp on a Challenge.
func WithExpires(expires string) ChallengeOption {
	return func(c *challengeConfig) { c.expires = expires }
}

// WithDigest sets the body digest on a Challenge.
func WithDigest(digest string) ChallengeOption {
	return func(c *challengeConfig) { c.digest = digest }
}

// WithDescription sets the human-readable description on a Challenge.
func WithDescription(desc string) ChallengeOption {
	return func(c *challengeConfig) { c.description = desc }
}

// WithMeta sets opaque metadata key-value pairs on a Challenge.
func WithMeta(meta map[string]string) ChallengeOption {
	return func(c *challengeConfig) { c.opaque = meta }
}

// WithHeader sets the HTTP field that must carry the Payment credential.
// Authorization is the implicit default and is not advertised on the wire;
// Payment-Authorization (any case) is advertised canonically. Any other value
// makes NewChallengeWithError fail with ErrUnsupportedCredentialHeader.
func WithHeader(header string) ChallengeOption {
	return func(c *challengeConfig) { c.header = canonicalCredentialHeader(header) }
}

// WithEchoedHeader sets the credential header a received credential's
// challenge echo carries, keeping its spelling, so a server rebuilding the
// challenge to check its ID binds the same value it issued (such as a
// lowercase payment-authorization). Use WithHeader for challenges you issue.
// As with WithHeader, Authorization is the implicit default and any value
// other than Payment-Authorization (compared case-insensitively) makes
// NewChallengeWithError fail with ErrUnsupportedCredentialHeader.
func WithEchoedHeader(header string) ChallengeOption {
	return func(c *challengeConfig) { c.header = AdvertisedCredentialHeader(header) }
}

// NewChallengeWithError creates a new Challenge with an HMAC-bound ID
// computed from secretKey over realm and the other challenge parameters (see
// GenerateChallengeIDWithError). It rejects invalid advertised credential
// headers and request values that JCS cannot represent without changing their
// numeric value. Check the ID of an echoed challenge with Challenge.VerifyID,
// and its Realm against the realm you expect.
func NewChallengeWithError(secretKey, realm, method, intent string, request map[string]any, opts ...ChallengeOption) (*Challenge, error) {
	cfg := &challengeConfig{}
	for _, o := range opts {
		o(cfg)
	}
	if err := validateDigest(cfg.digest); err != nil {
		return nil, err
	}

	requestB64, err := b64EncodeRequestWithError(request)
	if err != nil {
		return nil, err
	}

	id, err := GenerateChallengeIDWithError(GenerateChallengeIDInput{
		SecretKey: secretKey,
		Realm:     realm,
		Method:    method,
		Intent:    intent,
		Request:   request,
		Expires:   cfg.expires,
		Digest:    cfg.digest,
		Opaque:    cfg.opaque,
		Header:    cfg.header,
	})
	if err != nil {
		return nil, err
	}

	return &Challenge{
		ID:          id,
		Method:      method,
		Intent:      intent,
		Request:     request,
		Realm:       realm,
		RequestB64:  requestB64,
		Digest:      cfg.digest,
		Expires:     cfg.expires,
		Description: cfg.description,
		Opaque:      cfg.opaque,
		Header:      cfg.header,
	}, nil
}

// MarshalJSON emits the standard JSON challenge shape with a decoded request
// object, while keeping RequestB64 as an internal cache for header formatting.
func (c Challenge) MarshalJSON() ([]byte, error) {
	request, err := requestForJSON(c.Request, c.RequestB64)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		ID          string         `json:"id"`
		Method      string         `json:"method"`
		Intent      string         `json:"intent"`
		Request     map[string]any `json:"request"`
		Realm       string         `json:"realm"`
		Digest      string         `json:"digest,omitempty"`
		Expires     string         `json:"expires,omitempty"`
		Description string         `json:"description,omitempty"`
		Opaque      any            `json:"opaque,omitempty"`
		Header      string         `json:"header,omitempty"`
	}{
		ID:          c.ID,
		Method:      c.Method,
		Intent:      c.Intent,
		Request:     request,
		Realm:       c.Realm,
		Digest:      c.Digest,
		Expires:     c.Expires,
		Description: c.Description,
		Opaque:      c.opaqueJSON(),
		Header:      AdvertisedCredentialHeader(c.Header),
	})
}

// UnmarshalJSON accepts the standard JSON challenge shape and computes the
// cached RequestB64 field used by header serialization. As ParseChallenge,
// it accepts a header member only when it is Payment-Authorization (compared
// case-insensitively, kept as received) or null (treated as absent), and
// otherwise fails with ErrUnsupportedCredentialHeader.
func (c *Challenge) UnmarshalJSON(data []byte) error {
	var decoded struct {
		ID          string          `json:"id"`
		Method      string          `json:"method"`
		Intent      string          `json:"intent"`
		Request     json.RawMessage `json:"request"`
		Realm       string          `json:"realm,omitempty"`
		RequestB64  string          `json:"requestB64,omitempty"`
		Digest      string          `json:"digest,omitempty"`
		Expires     string          `json:"expires,omitempty"`
		Description string          `json:"description,omitempty"`
		Opaque      json.RawMessage `json:"opaque,omitempty"`
		Header      json.RawMessage `json:"header,omitempty"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}

	request, requestB64, err := decodeJSONRequest(decoded.Request, decoded.RequestB64)
	if err != nil {
		return err
	}
	opaque, preservedOpaque, err := decodeJSONOpaque(decoded.Opaque)
	if err != nil {
		return err
	}
	header, err := decodeJSONCredentialHeader(decoded.Header)
	if err != nil {
		return err
	}
	if err := validateDigest(decoded.Digest); err != nil {
		return err
	}

	*c = Challenge{
		ID:          decoded.ID,
		Method:      decoded.Method,
		Intent:      decoded.Intent,
		Request:     request,
		Realm:       decoded.Realm,
		RequestB64:  requestB64,
		Digest:      decoded.Digest,
		Expires:     decoded.Expires,
		Description: decoded.Description,
		Opaque:      opaque,
		Header:      header,

		opaqueB64: preservedOpaque,
	}
	return nil
}

// VerifyID reports whether the challenge ID is the HMAC that secretKey binds
// to the challenge's parameters, including c.Realm. It uses constant-time
// comparison. A parsed challenge whose issuer encoded opaque non-canonically
// is verified against that encoding, as it is echoed.
//
// VerifyID only proves that the holder of secretKey issued the ID for c.Realm;
// it does not check that c.Realm is a realm you serve. A server that shares
// secretKey across realms must also compare c.Realm with its own expected
// realm, or a challenge issued for another realm verifies here.
func (c *Challenge) VerifyID(secretKey string) bool {
	return c.verify(secretKey, c.Realm)
}

// VerifyIDWithKeys reports whether any of the keys binds the Challenge ID,
// as in VerifyID. It encodes the bound fields once and checks every key.
func (c *Challenge) VerifyIDWithKeys(keys ...string) bool {
	return c.verifyKeys(c.Realm, keys)
}

func (c *Challenge) verify(secretKey, realm string) bool {
	return c.verifyKeys(realm, []string{secretKey})
}

func (c *Challenge) verifyKeys(realm string, keys []string) bool {
	binding, err := challengeIDBinding(GenerateChallengeIDInput{
		Realm: realm, Method: c.Method, Intent: c.Intent, Request: c.Request,
		Expires: c.Expires, Digest: c.Digest, Opaque: c.Opaque, Header: c.Header,
	}, c.preservedOpaque())
	if err != nil {
		return false
	}
	matched := false
	for _, key := range keys {
		matched = ConstantTimeEqual(c.ID, signChallengeID(key, binding)) || matched
	}
	return matched
}

// CredentialHeader returns the HTTP field a client must use for the payment
// credential. Challenges that omit header default to Authorization, and
// Payment-Authorization is returned canonically in any case.
func (c *Challenge) CredentialHeader() string {
	header := canonicalCredentialHeader(c.Header)
	if header == "" {
		return HeaderAuthorization
	}
	return header
}

// decodeJSONCredentialHeader validates the raw header member of a JSON
// challenge: absent or null selects Authorization, and only a
// Payment-Authorization string may be present.
func decodeJSONCredentialHeader(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return parseReceivedCredentialHeader("", false)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", ErrUnsupportedCredentialHeader
	}
	return parseReceivedCredentialHeader(value, true)
}

// ToEcho returns the ChallengeEcho representation suitable for inclusion
// in a Credential.
func (c *Challenge) ToEcho() ChallengeEcho {
	reqB64 := c.RequestB64
	if reqB64 == "" {
		reqB64 = b64EncodeRequest(c.Request)
	}
	return ChallengeEcho{
		ID:      c.ID,
		Realm:   c.Realm,
		Method:  c.Method,
		Intent:  c.Intent,
		Request: reqB64,
		Expires: c.Expires,
		Digest:  c.Digest,
		Opaque:  c.Opaque,
		Header:  AdvertisedCredentialHeader(c.Header),

		opaqueB64: c.opaqueB64,
	}
}

func (e ChallengeEcho) toChallenge() Challenge {
	return Challenge{
		ID:         e.ID,
		Method:     e.Method,
		Intent:     e.Intent,
		Realm:      e.Realm,
		RequestB64: e.Request,
		Digest:     e.Digest,
		Expires:    e.Expires,
		Opaque:     e.Opaque,
		Header:     AdvertisedCredentialHeader(e.Header),

		opaqueB64: e.opaqueB64,
	}
}

func requestForJSON(request map[string]any, requestB64 string) (map[string]any, error) {
	if request != nil {
		return request, nil
	}
	if requestB64 == "" {
		return map[string]any{}, nil
	}
	decoded, err := B64Decode(requestB64)
	if err != nil {
		return nil, fmt.Errorf("mpp: invalid request encoding: %w", err)
	}
	return decoded, nil
}

func decodeJSONRequest(request json.RawMessage, requestB64 string) (map[string]any, string, error) {
	trimmed := bytes.TrimSpace(request)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		if requestB64 == "" {
			requestB64 = b64EncodeRequest(nil)
		}
		decoded, err := decodeRequestB64(requestB64)
		if err != nil {
			return nil, "", err
		}
		return decoded, requestB64, nil
	}

	decoded, requestFromJSON, err := parseJSONRequestValue(trimmed)
	if err != nil {
		return nil, "", err
	}

	if requestB64 == "" {
		requestB64 = requestFromJSON
		return decoded, requestB64, nil
	}

	decodedB64, err := decodeRequestB64(requestB64)
	if err != nil {
		return nil, "", err
	}
	if !ChallengeBoundJSONEqual(decoded, decodedB64) {
		return nil, "", fmt.Errorf("mpp: challenge request and requestB64 do not match")
	}
	return decoded, requestB64, nil
}

func parseJSONRequestValue(trimmed json.RawMessage) (map[string]any, string, error) {
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var requestB64 string
		if err := json.Unmarshal(trimmed, &requestB64); err != nil {
			return nil, "", err
		}
		decoded, err := decodeRequestB64(requestB64)
		if err != nil {
			return nil, "", err
		}
		return decoded, requestB64, nil
	}

	request, err := decodeJSONMap(trimmed)
	if err != nil {
		return nil, "", fmt.Errorf("mpp: request must be an object or base64url string: %w", err)
	}
	if request == nil {
		request = map[string]any{}
	}
	requestB64, err := b64EncodeRequestWithError(request)
	if err != nil {
		return nil, "", fmt.Errorf("mpp: invalid request encoding: %w", err)
	}
	return request, requestB64, nil
}

// decodeRequestB64 decodes a base64url challenge request, which must be a
// JSON object, as ParseChallenge requires.
func decodeRequestB64(requestB64 string) (map[string]any, error) {
	decoded, err := B64Decode(requestB64)
	if err != nil {
		return nil, fmt.Errorf("mpp: invalid request encoding: %w", err)
	}
	if decoded == nil {
		return nil, fmt.Errorf("mpp: invalid request encoding: must be a JSON object")
	}
	return decoded, nil
}

// decodeJSONOpaque decodes a JSON opaque value. For a base64url string it also
// returns the encoding to preserve, as preservedOpaqueB64 does.
func decodeJSONOpaque(raw json.RawMessage) (map[string]string, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, "", nil
	}

	if trimmed[0] == '"' {
		var encoded string
		if err := json.Unmarshal(trimmed, &encoded); err != nil {
			return nil, "", err
		}
		if encoded == "" {
			return map[string]string{}, "", nil
		}
		decoded, err := B64Decode(encoded)
		if err != nil {
			return map[string]string{"_raw": encoded}, "", nil
		}
		opaque := make(map[string]string, len(decoded))
		for key, value := range decoded {
			opaque[key] = anyStr(value)
		}
		return opaque, preservedOpaqueB64(opaque, encoded), nil
	}

	var opaque map[string]string
	if err := json.Unmarshal(trimmed, &opaque); err == nil {
		return opaque, "", nil
	}

	var opaqueAny map[string]any
	if err := json.Unmarshal(trimmed, &opaqueAny); err != nil {
		return nil, "", fmt.Errorf("mpp: opaque must be an object or base64url string: %w", err)
	}
	// mppx accepts an object opaque only when every value is a string.
	opaque = make(map[string]string, len(opaqueAny))
	for key, value := range opaqueAny {
		s, ok := value.(string)
		if !ok {
			return nil, "", fmt.Errorf("mpp: opaque object values must be strings")
		}
		opaque[key] = s
	}
	return opaque, "", nil
}

func opaqueForJSON(opaque map[string]string) any {
	if opaque == nil {
		return nil
	}
	if raw, ok := opaque["_raw"]; ok && len(opaque) == 1 {
		decoded, err := B64Decode(raw)
		if err != nil {
			return raw
		}
		result := make(map[string]string, len(decoded))
		for key, value := range decoded {
			result[key] = anyStr(value)
		}
		return result
	}
	return opaque
}

// preservedOpaqueB64 returns encoded when the canonical encoding of opaque
// does not reproduce it, or when opaque has a "_raw" key, which would
// otherwise be taken for the sentinel of an undecodable opaque. The canonical
// encoding is used in all other cases.
func preservedOpaqueB64(opaque map[string]string, encoded string) string {
	if encoded == "" {
		return ""
	}
	if _, hasRaw := opaque["_raw"]; !hasRaw {
		if canonical, err := b64EncodeSortedStringMap(opaque); err == nil && canonical == encoded {
			return ""
		}
	}
	return encoded
}

// preservedOpaque returns the issuer's opaque encoding while it still decodes
// to c.Opaque, and empty otherwise.
func (c *Challenge) preservedOpaque() string {
	if c.Opaque != nil && c.opaqueB64 != "" && opaqueEncodes(c.Opaque, c.opaqueB64) {
		return c.opaqueB64
	}
	return ""
}

// opaqueJSON returns the JSON opaque value: the preserved issuer encoding as a
// base64url string, so that it survives a JSON round trip, or the decoded map.
func (c *Challenge) opaqueJSON() any {
	if encoded := c.preservedOpaque(); encoded != "" {
		return encoded
	}
	return opaqueForJSON(c.Opaque)
}

// wireOpaque returns the opaque parameter to put on the wire. It returns the
// issuer's encoding when that encoding still decodes to opaque. Otherwise it
// returns the canonical encoding of opaque. Clients must not modify opaque, and
// servers can bind the challenge ID to the encoded value.
func wireOpaque(opaque map[string]string, encoded string) (string, error) {
	if encoded != "" && opaqueEncodes(opaque, encoded) {
		return encoded, nil
	}
	return b64EncodeSortedStringMap(opaque)
}

func opaqueEncodes(opaque map[string]string, encoded string) bool {
	decoded, err := B64Decode(encoded)
	if err != nil || len(decoded) != len(opaque) {
		return false
	}
	for key, value := range decoded {
		want, ok := opaque[key]
		if !ok || anyStr(value) != want {
			return false
		}
	}
	return true
}
