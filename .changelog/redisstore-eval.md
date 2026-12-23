---
github.com/tempoxyz/mpp-go: minor
---

Breaking: `redisstore.Store` now needs a Redis user and any proxy in front of it to allow EVAL and EVALSHA, which `Update` runs for the Tempo charge's broadcast records and lost-response recovery. Replay claims on an unused key are a plain `SET NX`, and claims the Tempo charge keeps forever get no Redis expiry, so `volatile-*` eviction policies never drop them.
