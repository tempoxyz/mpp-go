---
github.com/tempoxyz/mpp-go: patch
---

Added `ChargeParams.Intent`, so `Charge`, `ChargeMiddleware`, `Compose` and `ComposeMiddleware` serve offers of any intent the method provides, such as `session`, alongside charge offers on one route.
