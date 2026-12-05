---
github.com/tempoxyz/mpp-go: patch
---

Fixed the client `Transport` keeping a stale Payment credential in `Authorization` or `Payment-Authorization` when it pays a new Challenge that selects the other field: it now drops the Payment members of both fields before attaching the new credential, as mppx does. Other values in the field the Challenge does not select, such as a Bearer token, are kept unchanged, and `mpp.SplitAuthenticate` now starts a new scheme at a bare scheme token but not at an auth-param with whitespace before its `=`.
