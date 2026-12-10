---
github.com/tempoxyz/mpp-go: patch
---

Counted the Zone withdrawal fee in `client.WithMaxPayment` and `client.WithAuthorize` checks for Zone-funded Tempo charges, read just before the withdrawal is sent, as mppx does.
