---
github.com/tempoxyz/mpp-go: minor
---

Tempo charge servers now answer a paid Credential sent again for the same `GET` or `HEAD` request, or a request whose Challenge binds its body digest, with the original Receipt once instead of settling again, so a client whose response was lost can recover it. A recovered request does not call `PaymentSucceeded` again, and a route request with a verified identity is never recovered.
