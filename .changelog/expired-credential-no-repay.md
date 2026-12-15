---
github.com/tempoxyz/mpp-go: patch
---

Changed the HTTP client to return a 402 payment-expired that answers a Credential it created instead of paying the fresh Challenge it offers, as it already did for a Credential the caller set, since the expired Credential may already have settled.
