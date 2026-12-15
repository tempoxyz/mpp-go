---
github.com/tempoxyz/mpp-go: patch
---

`ParseCredential` and the MCP transport rejected a Credential whose Challenge echo had no `realm`, as mppx does. An empty realm was still accepted.
