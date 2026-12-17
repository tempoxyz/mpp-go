package mpp

import "github.com/tempoxyz/mpp-go/pkg/internal/challengemeta"

// IsSamePayment reports whether next asks for the same payment as c, a
// Challenge the payer already approved, so a Credential for next pays what
// the payer approved, as mppx's Challenge.isSamePayment.
//
// Servers issue a new Challenge on every 402, so its ID and Expires change,
// and they add issuance-only metadata to Opaque (the per-issuance nonce
// _mpp_nonce, mppx's legacy _mppx_nonce and _mppx_identity, and the expiry
// grace marker). Tempo sessions also advance methodDetails.sessionSnapshot.
// IsSamePayment ignores those and compares everything else: realm, method,
// intent, request, description, digest, credential header and the server's
// own metadata.
//
// Use it when a payer approves a Challenge, then fetches a fresh one before
// paying.
func (c *Challenge) IsSamePayment(next *Challenge) bool {
	if c == nil || next == nil {
		return false
	}
	approvedTerms, ok := c.paymentTerms()
	if !ok {
		return false
	}
	nextTerms, ok := next.paymentTerms()
	if !ok {
		return false
	}
	return ChallengeBoundJSONEqual(approvedTerms, nextTerms)
}

// paymentTerms returns c's payment terms, without the fields that change on
// every issuance. ok is false when its request doesn't decode.
func (c *Challenge) paymentTerms() (terms map[string]any, ok bool) {
	request, err := requestForJSON(c.Request, c.RequestB64)
	if err != nil {
		return nil, false
	}
	request = stableRequest(c.Method, c.Intent, request)
	terms = map[string]any{
		"realm":   c.Realm,
		"method":  c.Method,
		"intent":  c.Intent,
		"request": request,
	}
	if c.Description != "" {
		terms["description"] = c.Description
	}
	if c.Digest != "" {
		terms["digest"] = c.Digest
	}
	if header := AdvertisedCredentialHeader(c.Header); header != "" {
		terms["header"] = header
	}
	meta := make(map[string]string, len(c.Opaque))
	for key, value := range c.Opaque {
		if !challengemeta.IsReserved(key) && key != challengemeta.LegacyIdentityKey {
			meta[key] = value
		}
	}
	if len(meta) > 0 {
		terms["opaque"] = meta
	}
	return terms, true
}

// stableRequest returns request without the session snapshot a Tempo session
// advances. Snapshots advance session state; the session method validates
// them against the unchanged payment terms before authorizing the next
// Credential.
func stableRequest(method, intent string, request map[string]any) map[string]any {
	if method != "tempo" || intent != "session" {
		return request
	}
	details, ok := request["methodDetails"].(map[string]any)
	if !ok {
		return request
	}
	if _, ok := details["sessionSnapshot"]; !ok {
		return request
	}
	stable := make(map[string]any, len(request))
	for key, value := range request {
		stable[key] = value
	}
	rest := make(map[string]any, len(details))
	for key, value := range details {
		if key != "sessionSnapshot" {
			rest[key] = value
		}
	}
	if len(rest) > 0 {
		stable["methodDetails"] = rest
	} else {
		delete(stable, "methodDetails")
	}
	return stable
}
