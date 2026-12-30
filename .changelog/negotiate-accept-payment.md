---
github.com/tempoxyz/mpp-go: patch
---

Add `server.NegotiateAcceptPayment`, which orders Challenges a server built itself by a request's `Accept-Payment` header, as `server.ComposeMiddleware` does and mppx's `AcceptPayment.negotiate`.
