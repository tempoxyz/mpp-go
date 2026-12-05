---
github.com/tempoxyz/mpp-go: patch
---

Fixed the client `Transport` keeping a stale Payment credential in `Authorization` or `Payment-Authorization` when it pays a new Challenge that selects the other field: it now drops the Payment members of both fields before attaching the new credential, keeping other values such as a Bearer token, as mppx does.
