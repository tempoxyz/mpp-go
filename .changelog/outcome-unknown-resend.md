---
github.com/tempoxyz/mpp-go: patch
---

Changed the HTTP `client.Transport` and the MCP client to send the same Credential again when a server answers it with `payment-outcome-unknown`, as mppx does, except one the caller attached or a push Credential. Neither pays another Challenge for that request, and both return the unknown outcome with the Credential when no payment settles.
