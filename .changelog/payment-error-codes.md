---
github.com/tempoxyz/mpp-go: patch
---

Added a stable `Code` to `mpp.PaymentError`, derived from its problem type by `ErrorType.Code` and sent as the problem details `code` member, with `credential_replayed` for a replayed Credential. Added `mpp.ErrorCode(err)` to read the code of the first `PaymentError` in an error chain.
