package mpp

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"strings"
)

// ComputeBodyDigest returns the SHA-256 digest of body as the RFC 9530
// Byte Sequence "sha-256=:<base64>:", the form the core specification gives a
// challenge's digest parameter. Pass the raw request bytes so the digest
// binds exactly what the client sent.
func ComputeBodyDigest(body []byte) string {
	return "sha-256=:" + bodyDigestBase64(body) + ":"
}

// VerifyBodyDigest reports whether digest is the SHA-256 digest of body,
// using constant-time comparison. It accepts the RFC 9530 Byte Sequence
// "sha-256=:<base64>:" that ComputeBodyDigest returns and the form without
// colons, "sha-256=<base64>", which earlier releases and other SDKs issue.
func VerifyBodyDigest(digest string, body []byte) bool {
	want := "sha-256=" + bodyDigestBase64(body)
	return subtle.ConstantTimeCompare([]byte(want), []byte(normalizeBodyDigest(digest))) == 1
}

// bodyDigestBase64 returns the standard (padded) base64 of body's SHA-256.
func bodyDigestBase64(body []byte) string {
	h := sha256.Sum256(body)
	return base64.StdEncoding.EncodeToString(h[:])
}

// normalizeBodyDigest strips the colons of an RFC 9530 byte sequence and
// restores any padding it omits (RFC 8941 section 4.2.7):
// "sha-256=:<base64>:" becomes "sha-256=<base64>". Other text is unchanged.
func normalizeBodyDigest(digest string) string {
	value, ok := strings.CutPrefix(digest, "sha-256=:")
	if !ok {
		return digest
	}
	inner, ok := strings.CutSuffix(value, ":")
	if !ok || inner == "" || strings.Contains(inner, ":") {
		return digest
	}
	inner = strings.TrimRight(inner, "=")
	if inner == "" {
		return digest
	}
	return "sha-256=" + inner + strings.Repeat("=", (4-len(inner)%4)%4)
}
