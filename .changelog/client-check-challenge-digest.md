---
github.com/tempoxyz/mpp-go: patch
---

The HTTP `Transport` now refuses a Challenge whose `digest` is not the SHA-256 digest of the request body it would pay for, before any approval or Credential, and pays a later offer that matches instead.
