---
github.com/tempoxyz/mpp-go: patch
---

`DefaultCurrencyForChain` now returns pathUSD on Moderato and other non-mainnet chains instead of AlphaUSD, matching mppx and pympp. The Moderato faucet no longer sends AlphaUSD.
