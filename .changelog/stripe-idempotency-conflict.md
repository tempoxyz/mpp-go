---
github.com/tempoxyz/mpp-go: patch
---

Changed the Stripe charge server to reject a Credential whose PaymentIntent is still being processed or was already answered for the same idempotency key (a Stripe idempotency conflict or a replayed 4xx error) as an invalid Challenge instead of a verification failure, so clients stop retrying it, as mppx does.
