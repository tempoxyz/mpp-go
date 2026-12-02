---
github.com/tempoxyz/mpp-go: patch
---

Tempo charge servers reject hash (push) credentials for a challenge with `methodDetails.feePayer` true, and push-only routes no longer advertise sponsorship. The Tempo client refuses to pay a sponsored challenge with a hash credential.
