---
github.com/tempoxyz/mpp-go: patch
---

The Tempo charge client now pays a charge only when its `currency` is a TIP-20 token address, as the Tempo charge spec requires. It refuses any other before the payment policy runs or anything is signed, and `CanHandleChallenge` skips it so a transport can pay another offer.
