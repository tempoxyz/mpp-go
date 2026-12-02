---
github.com/tempoxyz/mpp-go: minor
---

Added `PaymentError.WithRetryAfter` and `PaymentError.RetryAfter`: `WritePaymentResponse` (and the Gin, Echo and Fiber adapters) send a `Retry-After` header with an error that sets it, rounded up to whole seconds, so servers can tell clients when to retry a temporary payment failure, as mppx does. Errors without it are answered as before.

