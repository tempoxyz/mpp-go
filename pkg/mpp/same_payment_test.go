package mpp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func samePaymentBase() Challenge {
	return Challenge{
		ID:      "ch_1",
		Realm:   "api.example.com",
		Method:  "tempo",
		Intent:  "charge",
		Request: map[string]any{"amount": "1000", "currency": "0x20c0000000000000000000000000000000000001"},
		Expires: "2026-12-02T23:00:00.000Z",
		Opaque:  map[string]string{"order": "one", "_mpp_nonce": "a"},
	}
}

func TestIsSamePaymentIgnoresIDExpiresAndIssuanceMetadata(t *testing.T) {
	base := samePaymentBase()
	for _, nonce := range []string{"_mpp_nonce", "_mppx_nonce", "_mppx_identity", "_mppx_expiry_grace"} {
		next := base
		next.ID = "ch_2"
		next.Expires = "2026-12-02T23:05:00.000Z"
		next.Opaque = map[string]string{"order": "one", nonce: "b"}
		assert.True(t, base.IsSamePayment(&next), nonce)
	}
}

func TestIsSamePaymentReadsChallengesAsReceived(t *testing.T) {
	base := samePaymentBase()
	next := base
	next.ID = "ch_2"
	next.Opaque = map[string]string{"order": "one", "_mpp_nonce": "b"}
	receivedHeader, err := FormatChallenge(&base)
	require.NoError(t, err)
	freshHeader, err := FormatChallenge(&next)
	require.NoError(t, err)
	received, err := ParseChallenge(receivedHeader)
	require.NoError(t, err)
	fresh, err := ParseChallenge(freshHeader)
	require.NoError(t, err)
	assert.True(t, received.IsSamePayment(fresh))
}

func TestIsSamePaymentIgnoresTempoSessionSnapshots(t *testing.T) {
	session := func(snapshot string) *Challenge {
		c := samePaymentBase()
		c.Intent = "session"
		c.Request = map[string]any{"amount": "1000", "methodDetails": map[string]any{"sessionSnapshot": snapshot}}
		return &c
	}
	assert.True(t, session("a").IsSamePayment(session("b")))
	changed := session("a")
	changed.Request = map[string]any{"amount": "2000"}
	assert.False(t, session("a").IsSamePayment(changed))
}

func TestIsSamePaymentRejectsChangedPaymentTerms(t *testing.T) {
	base := samePaymentBase()
	changes := map[string]func(*Challenge){
		"request": func(c *Challenge) {
			c.Request = map[string]any{"amount": "2000", "currency": "0x20c0000000000000000000000000000000000001"}
		},
		"realm":       func(c *Challenge) { c.Realm = "other.example.com" },
		"intent":      func(c *Challenge) { c.Intent = "session" },
		"description": func(c *Challenge) { c.Description = "Something else" },
		"digest":      func(c *Challenge) { c.Digest = "sha-256=:abc:" },
		"opaque":      func(c *Challenge) { c.Opaque = map[string]string{"order": "two", "_mpp_nonce": "a"} },
	}
	for name, change := range changes {
		next := base
		change(&next)
		assert.False(t, base.IsSamePayment(&next), name)
	}
}
