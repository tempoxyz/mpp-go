---
github.com/tempoxyz/mpp-go: patch
---

Fixed composed routes rejecting a Credential that no offer accepts, such as one scoped to another route, with the first offer's Challenge: the retry Challenge now comes from the offer with the Credential's terms, as mppx does.
