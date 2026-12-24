---
github.com/tempoxyz/mpp-go: patch
---

Fixed `pkg/mcp/jsonrpc` to read a Credential from a request's root-level `_meta` (new `Request.RootMeta`) and to ignore one sent on a notification (a decoded message with no `id` member; a `Request` built in Go is still paid), and servers to bind a Challenge's hex `currency` and `recipient` to the route case-insensitively, as mppx does. The Tempo charge server now fails verification, rather than refusing as replayed, a transaction that reverted onchain before broadcast (with `Details["revertedTransaction"]`) or whose receipt names another hash.
