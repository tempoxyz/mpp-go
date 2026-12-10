---
github.com/tempoxyz/mpp-go: patch
---

Rejected Tempo proof credentials signed by the source account's own key once that account has a config commitment, as mppx does: registering a TIP-1107 config retires the root key. A commitment that cannot be read rejects the proof.
