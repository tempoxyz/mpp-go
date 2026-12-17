---
github.com/tempoxyz/mpp-go: minor
---

Added `pkg/store`, mppx's shared `Store` interface with TTL puts, atomic `Update` and replay claims, implemented by `MemoryStore`, `redisstore` and `sqlstore`, which store values put with a TTL in mppx's `mppx:expiring` record and keep values put without one or written by `Update` forever, as mppx does; `tempo.Store` and related types became aliases of it. Breaking: `Store.Put` took a variadic `store.PutOptions`, so custom stores must add the parameter.
