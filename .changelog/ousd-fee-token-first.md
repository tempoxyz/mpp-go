---
github.com/tempoxyz/mpp-go: patch
---

Local fee payers defaulted to OUSD, the chain's default currency, then pathUSD as fee tokens, and picked the first whose balance covered the gas budget, falling back to pathUSD rather than OUSD as mppx does. Clients paying their own gas switched to another default fee token when their balance of the payment currency did not cover the amount plus gas.
