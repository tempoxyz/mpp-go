---
github.com/tempoxyz/mpp-go: patch
---

Unsponsored `transaction` (pull) credentials for Tempo charges without a `methodDetails.memo` now need an attribution memo bound to the Challenge on some transfer. Before, a server accepted them without one and refused them only when the node already held the transaction. Sponsored (fee payer) transactions keep the memo optional, and a transaction the server already broadcast for the same Challenge is still recovered on retry.
