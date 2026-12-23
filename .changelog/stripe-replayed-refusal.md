---
github.com/tempoxyz/mpp-go: patch
---

Changed the Stripe charge server to answer a Credential whose refusal Stripe replays for an earlier request, such as a decline, as a replayed Credential (invalid-challenge, "Payment has already been processed") instead of a verification failure, as mppx does.
