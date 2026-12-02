---
github.com/tempoxyz/mpp-go: minor
---

Changed the output format of `ComputeBodyDigest` to RFC 9530's `sha-256=:<base64>:`; verification still accepted the old colonless form. Unpaid 402 responses gained an `application/problem+json` body, and receipts preserved parsed timestamps and omitted milliseconds for whole-second timestamps.

During a rolling upgrade, upgrade every replica to this release or later before any issues the new form: older versions of `VerifyBodyDigest` reject it.
