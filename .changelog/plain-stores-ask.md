---
github.com/tempoxyz/mpp-go: minor
---

Breaking: the Stripe charge server's `Config.Store` is now required, as in mppx; pass `store.NewMemoryStore()` to keep records in one process. A stored charge record whose `stripeAccount` isn't a string now stays pending without asking Stripe, and a reservation whose deadline passed before it was written is refused.
