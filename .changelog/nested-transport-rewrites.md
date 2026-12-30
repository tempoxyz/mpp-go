---
github.com/tempoxyz/mpp-go: patch
---

A payment Transport now also refuses a request that another payment Transport sent when a RoundTripper between them changed its method, origin or path. New requests built from the forwarded request's context are still paid, unless they carry the same Accept-Payment value. A proxy that forwards a request's context and headers through its own payment Transport now gets an error.
