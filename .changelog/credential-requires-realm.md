---
github.com/tempoxyz/mpp-go: patch
---

`ParseCredential` and the MCP transport rejected a Credential whose Challenge echo had no `realm` (an empty realm was still accepted), as mppx does. The HTTP client returned the `402` instead of paying again when the caller's own Credential had no realm.
