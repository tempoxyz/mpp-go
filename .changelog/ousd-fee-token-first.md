---
github.com/tempoxyz/mpp-go: patch
---

Local fee payers without `AllowedFeeTokens` defaulted to OUSD first, then USDC.e on mainnet, then pathUSD, and picked the first whose balance covered the gas budget, else pathUSD. OUSD got a default fee-payer policy.
