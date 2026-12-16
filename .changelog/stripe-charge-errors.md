---
github.com/tempoxyz/mpp-go: patch
---

A failed Stripe charge is now caused by a `*chargeserver.ChargeError` (reach it with `errors.As`) with a `Code` (`stripe.card_declined`, `stripe.amount_too_small`, `stripe.token_rejected`, `stripe.request_rejected`, `stripe.payment_failed`, `stripe.outcome_unknown`), an `Outcome` (`not_charged` or `unknown`) and Stripe's fields for server logs. A charge Stripe refused is answered as verification-failed with that code and a fixed detail, so Stripe's message and decline code no longer reach the client. Only a 4xx counts as a refusal; a response without a readable Stripe error, an `api_error`, or a PaymentIntent left `processing`, `requires_capture` or in an unrecognized status is now payment-outcome-unknown, so the client does not pay again.
