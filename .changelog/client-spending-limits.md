---
github.com/tempoxyz/mpp-go: patch
---

Added client spending options that work with any payment method, as mppx's `maxPayment` and `authorize`: `client.WithMaxPayment` caps each payment per network and asset, and `client.WithAuthorize` approves each payment from its `Requirement`, both before any Credential is created; a refusal fails with `*client.PaymentLimitExceededError` or the hook's error.
