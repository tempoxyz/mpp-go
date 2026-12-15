---
github.com/tempoxyz/mpp-go: patch
---

`ParseCredential` rejected a credential whose challenge echo has no `realm`, as mppx does. An empty realm is still accepted.
