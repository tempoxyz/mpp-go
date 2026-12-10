---
github.com/tempoxyz/mpp-go: patch
---

Counted the Zone withdrawal fee in `client.WithMaxPayment` and `client.WithAuthorize` checks for Zone-funded Tempo charges, and refused a withdrawal whose fee rose above the approved one.
