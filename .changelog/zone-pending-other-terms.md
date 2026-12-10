---
github.com/tempoxyz/mpp-go: patch
---

Fixed the Tempo client starting a second Zone withdrawal when a retry's Challenge changed terms (such as its amount) for the same recipient while an earlier withdrawal was still unresolved; it now fails with `ZoneSettlementPendingError` naming the earlier Challenge, as mpp-rs does. A Challenge from another known origin is not held back, and is still paid on Tempo when it expires too soon for a Zone withdrawal. A retry the Zone cannot pay, such as a pull-only Challenge, is held back too rather than paid on Tempo, and is approved by `WithAuthorize` and `WithMaxPayment` while the Transport selects an offer, so a refusal moves on to the next offer.
