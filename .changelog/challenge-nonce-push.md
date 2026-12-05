---
github.com/tempoxyz/mpp-go: patch
---

Tempo charge servers rejected push (hash, Zone) and proof credentials with `invalid-challenge` for a Challenge without a nonce, as mppx does, so with `WithChallengeNonce(false)` or custom-issued Challenges lacking `_mpp_nonce` they accepted only pull (transaction) credentials. A Zone withdrawal whose memo isn't bound to the Challenge failed with `verification-failed` instead of being treated as a replayed credential.

Before upgrading a server that issues Challenges without a nonce, move its Tempo charge routes to pull mode with no Zones and drain outstanding push-capable Challenges: wait past their expiry, plus `ZoneCredentialGrace` on routes that accept Zones. An upgraded server rejects a hash, Zone or proof credential for a Challenge issued without a nonce, even one an older server issued, after the payer has already sent its payment.
