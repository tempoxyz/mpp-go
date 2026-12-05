---
github.com/tempoxyz/mpp-go: patch
---

Tempo charge servers rejected push (hash, Zone) and proof credentials with `invalid-challenge` for a Challenge without a nonce, as mppx does, so with `WithChallengeNonce(false)` or custom-issued Challenges lacking `_mpp_nonce` they accepted only pull (transaction) credentials. A Zone withdrawal whose memo isn't bound to the Challenge failed with `verification-failed` instead of being treated as a replayed credential.

Before upgrading a server that issues Challenges without a nonce, turn the nonce on with its current release (drop `WithChallengeNonce(false)`, or add `_mpp_nonce` to custom-issued Challenges), keep its modes and Zones unchanged, and wait until its nonce-less Challenges expire, plus `ZoneCredentialGrace` on routes that accept Zones. Changing modes or Zones instead rejects outstanding hash and Zone credentials at once, as both are part of the HMAC-bound request, and an upgraded server rejects a hash, Zone or proof credential for any Challenge issued without a nonce, even after the payer has paid.
