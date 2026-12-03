---
github.com/tempoxyz/mpp-go: patch
---

Tempo charge servers rejected hash (push) credentials for a challenge with `methodDetails.feePayer` true and stopped advertising push on sponsored routes (Zone routes excepted); the Tempo client stopped pushing for a sponsored challenge, and still paid one from a Zone.

Before upgrading, drain outstanding sponsored Challenges: wait past their expiry, plus `ZoneCredentialGrace` on routes that accept Zones. An upgraded server rejects a hash credential for a sponsored Challenge an older server issued, and on a sponsored push-only route also a Zone credential (its Challenge no longer matches the route), after the payer has already sent its transfer or withdrawal. Upgrading every replica at once does not avoid this.
