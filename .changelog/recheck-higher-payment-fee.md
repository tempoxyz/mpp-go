---
github.com/tempoxyz/mpp-go: patch
---

Changed the client's spending approval for a payment that adds a fee (a Tempo Zone withdrawal) to run again when a retry of the same Challenge pays anew with a higher fee than the one approved, so `WithMaxPayment` and `WithAuthorize` see the new total.
