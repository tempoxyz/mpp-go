---
github.com/tempoxyz/mpp-go: minor
---

Changed the output format of `ComputeBodyDigest` to RFC 9530's `sha-256=:<base64>:`; verification still accepted the old colonless form. Unpaid 402 responses gained an `application/problem+json` body, and receipts preserved parsed timestamps and omitted milliseconds for whole-second timestamps.

Before you upgrade any replica to this release, run 0.8.0 or later on every replica: 0.7.0 and earlier rejected the new digests.
