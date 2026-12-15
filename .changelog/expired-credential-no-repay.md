---
github.com/tempoxyz/mpp-go: patch
---

Changed the HTTP client and the MCP client middleware to stop after a payment-expired answer to a Credential they sent, instead of paying the fresh Challenge it offers, since the expired Credential may already have settled. The HTTP client returns the 402 and the MCP client returns a `ReconciliationError` holding the sent Credential, and either resends that Credential when it selects the same Challenge again.
