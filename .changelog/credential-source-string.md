---
github.com/tempoxyz/mpp-go: patch
---

`ParseCredential` rejects a credential whose `source` is present but not a string (including `null`), as mppx does, instead of converting it to text.
