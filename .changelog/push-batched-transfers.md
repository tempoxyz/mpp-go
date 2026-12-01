---
github.com/tempoxyz/mpp-go: patch
---

Fixed Tempo charge servers to accept a push (hash) payment batched with payments for other challenges of the same realm, counting a split without this challenge's attribution memo only when the source's transfers pay no other challenge. Fixed Tempo charge clients to pay a challenge with `methodDetails.memo` by pull and to refuse a hash or Zone payment for it.
