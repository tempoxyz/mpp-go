---
github.com/tempoxyz/mpp-go: patch
---

Returned a replayed-credential error (`invalid-challenge`) instead of `verification-failed` when Stripe reports an idempotently replayed PaymentIntent, so clients stop instead of paying the fresh Challenge, as in mppx.
