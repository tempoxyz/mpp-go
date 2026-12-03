package mpp

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"

	"github.com/tempoxyz/mpp-go/pkg/internal/bodydigest"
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
	return subtle.ConstantTimeCompare([]byte(want), []byte(bodydigest.Normalize(digest))) == 1
}

// bodyDigestBase64 returns the standard (padded) base64 of body's SHA-256.
func bodyDigestBase64(body []byte) string {
	h := sha256.Sum256(body)
	return base64.StdEncoding.EncodeToString(h[:])
}
