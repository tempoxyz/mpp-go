---
github.com/tempoxyz/mpp-go: patch
---

`ParseChallenge` and `ParseCredential` now reject a digest that does not start with `sha-256=`, as mppx does.
