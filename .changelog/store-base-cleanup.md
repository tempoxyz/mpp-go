---
github.com/tempoxyz/mpp-go: minor
---

Breaking: the base `store.Store` (and `tempo.Store`) now has only mppx's `Get`, `Put` and `Delete`: removed `PutIfAbsent`, `store.ExpiringStore` and `tempo.ExpiringStore` with `PutIfAbsentUntil` (claim replay keys with `store.TryClaim` and `store.ReleaseClaim`, and use `AtomicStore.Update` for other read-modify-writes), `tempo.ExpiringPutStore` with the `PutUntil` method of `MemoryStore`, `redisstore.Store` and `sqlstore.Store` (call `Put` with `store.PutOptions{TTL: ...}`), and `redisstore.New`'s ignored `ttl` parameter (call `redisstore.New(client)`). The Tempo charge server's `Config.Store` and `IntentConfig.Store` must now implement `tempo.AtomicStore` (every built-in store does), and it claims replay keys with `store.TryClaim`, as mppx's charge server does; replay keys written by earlier releases still count as used. The Stripe charge server's `Config.Store` is a `store.AtomicStore`.
