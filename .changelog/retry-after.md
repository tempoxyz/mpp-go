---
github.com/tempoxyz/mpp-go: patch
---

Added `PaymentError.WithRetryAfter`, so servers can send a `Retry-After` header telling clients when to retry a temporary payment failure.
