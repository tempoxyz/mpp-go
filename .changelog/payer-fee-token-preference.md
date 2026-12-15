---
github.com/tempoxyz/mpp-go: patch
---

Fixed the Tempo charge client to pay an unsponsored transaction's fee in the payer's fee-token preference, read from the fee manager, when one is set and no `FeeToken` is configured, as mppx does. Before, it set the charge currency and overrode the preference. A preference that cannot be read keeps the earlier choice; access keys keep the charge currency.
