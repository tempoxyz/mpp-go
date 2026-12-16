---
github.com/tempoxyz/mpp-go: patch
---

Added a stable `Code` to `mpp.PaymentError`, derived from its problem type (`verification_failed`, `payment_expired`) by the new `ErrorType.Code`, and sent as the problem details `code` member. `ErrCredentialReplayed` reports `credential_replayed`, so a replay can be told apart from another invalid Challenge. Added `mpp.ErrorCode(err)` to read the code of the first `PaymentError` in an error chain instead of matching messages. Problem details decoded from a peer keep the peer's `code`.
