---
github.com/tempoxyz/mpp-go: patch
---

Changed the Tempo charge server to require, for a transaction credential answering a Challenge with a body digest, that the primary transfer carry the Challenge's attribution memo (unless the request sets `methodDetails.memo`), as mppx does: the transaction is then what binds the payment to that request body.
