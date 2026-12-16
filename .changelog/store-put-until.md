---
github.com/tempoxyz/mpp-go: patch
---

Added `tempo.ExpiringPutStore`, an optional `PutUntil` that stores a value with an expiry, implemented by `MemoryStore`, `redisstore.Store` and `sqlstore.Store`. With `ExpireReplayKeys`, the Tempo charge now writes the Receipt it keeps for recovering a lost response with its recovery window as that expiry.
