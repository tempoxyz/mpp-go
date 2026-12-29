---
github.com/tempoxyz/mpp-go: patch
---

Bind a Credential to its route in one core function that runs before any method code: the echoed Challenge is compared with the server's own realm, method, intent, request, expiry, opaque metadata and body digest, and methods receive the route's request instead of the Credential's echo. The Tempo relay's validation now uses the request the server passes rather than decoding the echo.
