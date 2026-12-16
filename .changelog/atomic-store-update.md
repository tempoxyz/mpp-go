---
github.com/tempoxyz/mpp-go: patch
---

Added `tempo.AtomicStore`, an optional `Update` for an atomic read-modify-write of one key, like mppx's `AtomicStore.update`, implemented by `MemoryStore`, `redisstore.Store` and `sqlstore.Store`.
