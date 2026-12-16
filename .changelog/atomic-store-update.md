---
github.com/tempoxyz/mpp-go: patch
---

Added `pkg/store`, the key-value store interface every payment method shares, matching mppx's `Store`: `store.Store`, `store.Put` with an optional `PutOptions.TTL` (`ExpiringPutStore.PutUntil`), `store.AtomicStore` with an atomic `Update` returning a `Change`, and the replay claim helpers `store.TryClaim` and `store.ReleaseClaim`. `MemoryStore`, `redisstore.Store` and `sqlstore.Store` implement all of it. `tempo.Store`, `tempo.ExpiringStore`, `tempo.AtomicStore` and `tempo.MemoryStore` are now aliases of the `pkg/store` types, so existing code keeps compiling.
