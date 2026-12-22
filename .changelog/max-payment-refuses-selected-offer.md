---
github.com/tempoxyz/mpp-go: patch
---

The HTTP Transport now fails with a `*ChallengesRejectedError` (unwrapping to `*PaymentLimitExceededError` or the `WithAuthorize` error) when `WithMaxPayment` or `WithAuthorize` refuses the selected offer, instead of paying a later offer, as mppx does.
