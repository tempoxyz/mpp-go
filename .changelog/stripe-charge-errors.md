---
github.com/tempoxyz/mpp-go: patch
---

A failed Stripe charge became caused by a `*chargeserver.ChargeError` with a `Code`, an `Outcome` and Stripe's fields, and a refusal was answered as verification-failed with that code and a fixed detail instead of Stripe's message. Only a 4xx with a readable Stripe error counted as a refusal; any other failure, an idempotency conflict or a PaymentIntent that may still charge became payment-outcome-unknown.
