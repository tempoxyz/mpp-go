---
github.com/tempoxyz/mpp-go: patch
---

Client.Do, NewHTTPClient and NewHTTPTransport share one payment Transport, and building a Transport on top of another payment Transport now fails at construction instead of on the first request.
