---
github.com/tempoxyz/mpp-go: patch
---

A payment `Transport` now refuses to send through another payment `Transport`, directly (an error from `NewHTTPTransport`, `NewHTTPClient` or `Client.Do` with `WithHTTPClient` of a payment client) or through a wrapping `http.RoundTripper` (an error from `RoundTrip` before the request is sent). Previously the inner Transport paid with its own options before the outer one applied its spending limits and hooks.
