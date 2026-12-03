---
github.com/tempoxyz/mpp-go: patch
---

Servers now order their 402 offers by the request's `Accept-Payment` q-values and drop offers it gives `q=0` or does not match, as mppx does; a missing or malformed header, or one that accepts no offer, still returns every offer in server order.
