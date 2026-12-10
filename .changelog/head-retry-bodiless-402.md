---
github.com/tempoxyz/mpp-go: patch
---

Stopped the client from paying a new Challenge when a paid `HEAD` retry gets a 402 with no problem details. A `HEAD` response has no body to report `invalid-challenge`, so the client returns the 402 instead of paying twice.
