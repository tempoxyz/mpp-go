---
github.com/tempoxyz/mpp-go: patch
---

Tempo charge servers now accept a push (hash) payment batched with payments for other challenges, ignoring transfers that carry another challenge's attribution memo. A split counts only a transfer that carries this challenge's attribution memo or no attribution memo, and a plain split counts only when the transaction pays no other challenge.
