---
github.com/tempoxyz/mpp-go: patch
---

Added `Challenge.IsSamePayment`, which reports whether a freshly issued Challenge asks for the payment a payer approved, ignoring the ID, expiry, issuance-only opaque metadata (such as `_mpp_nonce`) and Tempo session snapshots, as mppx's `Challenge.isSamePayment` does.
