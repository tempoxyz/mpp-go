---
github.com/tempoxyz/mpp-go: patch
---

Changed `ComputeBodyDigest` to return the RFC 9530 Byte Sequence `sha-256=:<base64>:` the core specification uses, while verification still accepts the form without colons. Unpaid 402 responses now carry an `application/problem+json` payment-required body, and receipts keep a parsed timestamp as given and write a whole-second timestamp without milliseconds, as mppx does.
