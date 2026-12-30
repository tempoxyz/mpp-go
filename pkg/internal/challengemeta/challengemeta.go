// Package challengemeta names the opaque metadata keys that Challenge
// issuance reserves, as in mppx's ChallengeMeta, so the server that sets
// them and the clients that compare Challenges strip the same keys.
package challengemeta

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// NonceKey is the key of the random issuance nonce, the key every MPP SDK
// uses.
const NonceKey = "_mpp_nonce"

// LegacyNonceKey is the issuance nonce key mppx and mpp-go releases 0.7.0 to
// 0.9.0 set, still accepted on verification.
const LegacyNonceKey = "_mppx_nonce"

// ExpiryGraceKey marks a Challenge whose intent accepts some of its
// Credentials for a while after it expires, as mppx's
// ChallengeMeta.withExpiryGrace. The Challenge HMAC binds it.
const ExpiryGraceKey = "_mppx_expiry_grace"

// ExpiryGraceValue is the value of ExpiryGraceKey this release issues, as
// mppx. Earlier releases issued LegacyExpiryGraceValue and held only Zone
// withdrawal claims through the grace, so only this value grants the grace to
// hash credentials.
const ExpiryGraceValue = "2"

// LegacyExpiryGraceValue is the value of ExpiryGraceKey earlier releases
// issued, still accepted for zone credentials.
const LegacyExpiryGraceValue = "1"

// HasExpiryGrace reports whether opaque carries the expiry grace marker, from
// this or an earlier release.
func HasExpiryGrace(opaque map[string]string) bool {
	value := opaque[ExpiryGraceKey]
	return value == ExpiryGraceValue || value == LegacyExpiryGraceValue
}

// HasHashExpiryGrace reports whether opaque carries the expiry grace marker
// this release issues, which earlier releases never did: only such a
// Challenge's transaction hash claims last through the grace.
func HasHashExpiryGrace(opaque map[string]string) bool {
	return opaque[ExpiryGraceKey] == ExpiryGraceValue
}

// expiryGraceLengthPrefix starts the value of ExpiryGraceKey on a Challenge
// that binds the length of its grace, in milliseconds.
const expiryGraceLengthPrefix = "ms="

// ExpiryGraceLengthValue returns the value of ExpiryGraceKey for a Challenge
// issued with a grace of the given length, such as ms=60000, as mppx.
// Releases before it, and intents whose grace is ExpiryGraceValue's, give such
// a Challenge none.
func ExpiryGraceLengthValue(grace time.Duration) string {
	return expiryGraceLengthPrefix + strconv.FormatInt(grace.Milliseconds(), 10)
}

// ExpiryGraceLength returns the length of the grace opaque's expiry grace
// marker binds, and zero when it binds none. One too long for a Duration is
// the longest one.
func ExpiryGraceLength(opaque map[string]string) time.Duration {
	digits, ok := strings.CutPrefix(opaque[ExpiryGraceKey], expiryGraceLengthPrefix)
	if !ok || digits == "" || strings.Trim(digits, "0123456789") != "" {
		return 0
	}
	const longest = math.MaxInt64 / int64(time.Millisecond)
	ms, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || ms > longest {
		ms = longest // Only digits, so err is out of range.
	}
	return time.Duration(ms) * time.Millisecond
}

// LegacyIdentityKey is the issuance-only identity nonce of earlier mppx
// releases. Clients comparing payment terms ignore it, as mppx's
// ChallengeMeta.routeMeta.
const LegacyIdentityKey = "_mppx_identity"

// ReservedKeys are the keys issuance sets on its own. They are not part of
// the terms a Challenge asks to pay: two Challenges that differ only in them
// accept each other's Credentials.
var ReservedKeys = [...]string{NonceKey, LegacyNonceKey, ExpiryGraceKey}

// IsReserved reports whether key is one of ReservedKeys.
func IsReserved(key string) bool {
	for _, reserved := range ReservedKeys {
		if key == reserved {
			return true
		}
	}
	return false
}
