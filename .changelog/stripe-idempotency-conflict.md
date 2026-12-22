---
github.com/tempoxyz/mpp-go: patch
---

Changed the Stripe charge server to reject a Credential whose PaymentIntent request is still in flight for the same idempotency key (a Stripe idempotency conflict) as an invalid Challenge instead of a verification failure, so clients stop retrying it, as mppx does.
