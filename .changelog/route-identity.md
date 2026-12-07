---
github.com/tempoxyz/mpp-go: patch
---

Added route identity verifiers: `ChargeParams.Identity` checks a request's identity before the HTTP payment flow issues a Challenge or reads a Credential, answering a rejection with 401, 403 or 503 as mppx does. `AnyOf` accepts any of several proofs, and handlers read verified values with `IdentityValueFromContext`.
