---
github.com/tempoxyz/mpp-go: minor
---

Removed the deprecated APIs whose counterparts mppx removed: the combined `Verify` intent hook, `Mpp.VerifyCredential`, `ChallengeRebuilder`, the Tempo server's `ZoneCredentialGrace` and the MCP client's `OnPaymentRequired`. `server.NewIntent` now requires a `Broadcast` hook, with `Validate` optional, as mppx's `Method.toServer`.

| Removed | Use |
| --- | --- |
| `server.IntentHooks.Verify`, `server.VerifyFunc` | `server.IntentHooks.Broadcast` (a `server.BroadcastFunc`, same signature), with an optional `Validate` |
| `(*server.Mpp).VerifyCredential` | `(*server.Mpp).BroadcastCredential` |
| `server.ChallengeRebuilder` (`RebuildChallengeOnFailure`) | Nothing: the retry Challenge is always the original one |
| `tempo/server` `Config.ZoneCredentialGrace`, `IntentConfig.ZoneCredentialGrace` | `CredentialGrace` |
| `tempo/server` `MaxZoneCredentialGrace` | `MaxCredentialGrace` |
| `mcp/client` `Config.OnPaymentRequired`, the `OnPaymentRequired` type | `Config.OnChallenge`: return an error wrapping `ErrPaymentDeclined` to decline, or `(nil, nil)` to pay |
| `mcp/client` `WithOnPaymentRequired` | `WithOnChallenge` (`nil` pays without asking) |
