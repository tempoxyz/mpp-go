---
github.com/tempoxyz/mpp-go: patch
---

Changed the Tempo charge server to require the Challenge's attribution memo on a transaction credential's primary transfer when the Challenge has a body digest and the request sets no `methodDetails.memo`, as mppx does. A retry of a transaction the server already broadcast for that Challenge still settles.
