---
github.com/tempoxyz/mpp-go: minor
---

Tempo charge now rejects push (hash, zone) and proof credentials for a challenge issued without a per-issuance nonce (`WithChallengeNonce(false)`), answering `invalid-challenge`; pull (transaction) credentials are still accepted. A Zone withdrawal whose memo isn't bound to the challenge now fails with `verification-failed` instead of being treated as a replayed credential.
