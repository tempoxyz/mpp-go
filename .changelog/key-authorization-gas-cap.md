---
github.com/tempoxyz/mpp-go: patch
---

Raised the Tempo charge server's sponsor gas cap for transactions that carry a key authorization from 8,000,000 to 15,000,000, and scaled their default total fee budget with it (from 5e16 to 3.75e17, the same budget per unit of gas), so a fee payer accepts the first payment from a Tempo ID access key (about 9.7M gas). An explicit `FeePayerPolicy.MaxTotalFee` still replaces the default.
