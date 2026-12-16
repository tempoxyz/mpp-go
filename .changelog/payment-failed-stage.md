---
github.com/tempoxyz/mpp-go: patch
---

Added `mpp.PaymentStage` and `mpp.WithPaymentStage`: the error a `PaymentFailed` hook receives now names the verification step that raised it (such as `simulateTempoTransaction` or `sendRawTransaction` for Tempo charges), like the `stage` of mppx's `payment.failed`.
