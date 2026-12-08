---
github.com/tempoxyz/mpp-go: patch
---

Added the Stripe `charge` method: `pkg/stripe/server` confirms a Shared Payment Token as a Stripe PaymentIntent, with optional Stripe Connect settlement, and `pkg/stripe/client` pays a Stripe Challenge with an SPT. Composed routes leave out an offer its method can't charge (`server.ErrOfferUnavailable`), such as a Stripe amount below Stripe's minimum.
