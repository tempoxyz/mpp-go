---
github.com/tempoxyz/mpp-go: minor
---

Added the Stripe `charge` method: `pkg/stripe/server` confirms a Shared Payment Token as a Stripe PaymentIntent, with optional Stripe Connect settlement, and `pkg/stripe/client` pays a Stripe Challenge with an SPT.
