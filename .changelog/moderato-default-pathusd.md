---
github.com/tempoxyz/mpp-go: patch
---

`DefaultCurrencyForChain` returned pathUSD instead of AlphaUSD on Moderato and other non-mainnet chains, matching mppx and pympp, because the Moderato faucet stopped sending AlphaUSD.
