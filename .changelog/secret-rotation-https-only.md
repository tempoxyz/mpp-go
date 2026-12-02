---
github.com/tempoxyz/mpp-go: patch
---

Added `server.WithPreviousSecretKeys` (and `VerifyParams.PreviousSecretKeys`) so Challenges issued before a secret rotation still verify, as mppx's secret key list does. Added HTTPS-only mode, mppx's `requireHttps`: `server.WithRequireHTTPS` answers plain-HTTP payment requests with 400 and no Challenge, `client.WithRequireHTTPS` refuses to pay for a non-HTTPS, non-loopback URL with `client.ErrHTTPSRequired`, and both default to the `MPP_REQUIRE_HTTPS` environment variable.
