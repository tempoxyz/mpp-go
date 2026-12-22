---
github.com/tempoxyz/mpp-go: patch
---

Added `OnChallenge` to the MCP client's `Config` and a per-call `WithOnChallenge`, matching the HTTP client's `OnChallengeFunc`: return a Credential to send it, `(nil, nil)` to pay with the method's Credential, or an error wrapping `ErrPaymentDeclined` to decline. Deprecated `OnPaymentRequired` and `WithOnPaymentRequired`, which still work.
