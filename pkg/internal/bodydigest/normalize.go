// Package bodydigest handles equivalent body digest encodings.
package bodydigest

import "strings"

// Normalize strips the colons of an RFC 9530 byte sequence and
// restores any padding it omits (RFC 8941 section 4.2.7):
// "sha-256=:<base64>:" becomes "sha-256=<base64>". Other text is unchanged.
func Normalize(digest string) string {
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
