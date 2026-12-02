---
github.com/tempoxyz/mpp-go: patch
---

Tempo charge servers rejected hash (push) credentials for a challenge with `methodDetails.feePayer` true and stopped advertising push on sponsored routes (Zone routes excepted); the Tempo client stopped pushing for a sponsored challenge, and still paid one from a Zone.

Before a rolling upgrade, drain outstanding sponsored Challenges or upgrade every replica at once: an upgraded server rejects a hash credential for a sponsored Challenge an older server issued, after the payer has broadcast its transfer.
