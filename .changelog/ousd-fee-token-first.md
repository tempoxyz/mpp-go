---
github.com/tempoxyz/mpp-go: minor
---

A local fee payer without `AllowedFeeTokens` now pays gas in OUSD first: its default fee tokens are OUSD, USDC.e, then pathUSD on mainnet, and OUSD, then pathUSD on Moderato (other chains keep pathUSD). It still uses the first of these it holds a balance of, falling back to the first. OUSD now has a default fee-payer policy, so sponsored transactions that pay gas in OUSD are accepted by default.
