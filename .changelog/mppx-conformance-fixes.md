---
github.com/tempoxyz/mpp-go: patch
---

Fixed `pkg/mcp/jsonrpc` to read a Credential from a request's root-level `_meta` (new `Request.RootMeta`) and to ignore one sent on a notification (no `id`), and servers to bind a Challenge's hex `currency` and `recipient` to the route case-insensitively, as mppx does. The Tempo charge server now fails verification, rather than refusing as replayed, a transaction that reverted onchain before broadcast (with `Details["revertedTransaction"]`) or whose receipt names another hash, and keeps no broadcast record for a first send the node already held from another submission.
