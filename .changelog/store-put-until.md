---
github.com/tempoxyz/mpp-go: patch
---

The Tempo charge now writes the Receipt it keeps for recovering a lost response with a `Put` whose TTL ends at its recovery window (the Challenge's expiry plus the Zone redemption grace), as mppx's `put` with `ttlMs` does, so stores reclaim records that are never read again.
