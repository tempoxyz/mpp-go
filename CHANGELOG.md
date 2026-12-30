# Changelog

## `github.com/tempoxyz/mpp-go@0.16.1`

### Patch Changes

- Fixed composed routes rejecting a Credential that no offer accepts, such as one scoped to another route, with the first offer's Challenge: the retry Challenge now comes from the offer with the Credential's terms, as mppx does. (by @brendanjryan, [#474](https://github.com/tempoxyz/mpp-go/pull/474))
- A payment Transport now refuses every request sent below another payment Transport with the context that Transport forwarded, whatever its method, origin, path or headers, so a RoundTripper that rewrites the request no longer lets an inner Transport pay outside the outer one's limits and hooks. A new request built from the forwarded context, such as one a handler called in process sends to an upstream API, is refused too: send it with a context that is not derived from the forwarded one. (by @brendanjryan, [#475](https://github.com/tempoxyz/mpp-go/pull/475))

## `github.com/tempoxyz/mpp-go@0.16.0`

### Minor Changes

- Added `Sponsorship` to the Tempo server `Config` and `IntentConfig`: one typed value that holds a `FeePayer` (`LocalKeyFeePayer`, `SignerFeePayer`, `URLFeePayer` or `*HostedFeePayer`) with the allowed fee tokens and sponsorship policy, so a local signer and a hosted service can no longer be combined. Added `Config.Validate` and `Sponsorship.Validate`, which `New` and `NewIntent` run. The flat `FeePayerSigner`, `FeePayerPrivateKey`, `FeePayerURL`, `HostedFeePayer`, `AllowedFeeTokens`, `FeePayerPolicy` and `FeeToken` fields are deprecated, still work and map onto `Sponsorship`; setting any of them together with `Sponsorship` is an error. (by @brendanjryan, [#463](https://github.com/tempoxyz/mpp-go/pull/463))

### Patch Changes

- Parse WWW-Authenticate challenges, Authorization credentials and Accept-Payment lists with one RFC 9110 auth-param tokenizer (`pkg/internal/authparam`) instead of separate hand-written scanners. Parsing behavior is unchanged. (by @brendanjryan, [#467](https://github.com/tempoxyz/mpp-go/pull/467))
- Add `CredentialGrace` to `server.IntentHooks`, so an intent built with `server.NewIntent` can accept a Credential for a payment made in time but presented after its Challenge expires, as mppx's `credentialGraceMs` on `Method.toServer`. The length is bound to each Challenge when it is issued. Of composed offers with the same terms, a Credential now goes to the one that issues Challenges with its grace. (by @brendanjryan, [#471](https://github.com/tempoxyz/mpp-go/pull/471))
- Add `MaxPayments` and `MaxResends` to the MCP client's `Config`, and `mcpclient.WithMaxPayments` and `mcpclient.WithMaxResends` to override them for one call, limiting how many new Credentials one tool call may create and how often it may send one again, as mppx's `McpClient` `maxPayments` and `maxResends`. A call over a limit ends with a `*client.PaymentLimitExceededError` whose `Reason` is `count`, with new `Credential` and `Cause` fields. (by @brendanjryan, [#470](https://github.com/tempoxyz/mpp-go/pull/470))
- Add `server.NegotiateAcceptPayment`, which orders Challenges a server built itself by a request's `Accept-Payment` header, as `server.ComposeMiddleware` does and mppx's `AcceptPayment.negotiate`. (by @brendanjryan, [#469](https://github.com/tempoxyz/mpp-go/pull/469))
- The HTTP Transport and MCP client decide whether to pay, resend the same Credential or stop through one payment lifecycle, ported from mppx. Behavior is unchanged. (by @brendanjryan, [#462](https://github.com/tempoxyz/mpp-go/pull/462))
- Route the Tempo charge replay claims (transaction hash, proof, sponsored transaction and Zone withdrawal) and the Stripe charge records through one internal replay ledger: claims are made once per key and owner, released only by their own attempt after a failure, and a Stripe charge with an unknown outcome stays pending for recovery. Stored key formats and values are unchanged. (by @brendanjryan, [#465](https://github.com/tempoxyz/mpp-go/pull/465))
- Bind a Credential to its route in one core function that runs before any method code: the echoed Challenge is compared with the server's own realm, method, intent, request, expiry, opaque metadata and body digest, and methods receive the route's request instead of the Credential's echo. The Tempo relay's validation now uses the request the server passes rather than decoding the echo. (by @brendanjryan, [#464](https://github.com/tempoxyz/mpp-go/pull/464))
- Fixed a flaky route-binding test by recording relay calls separately for each subtest. SDK behavior is unchanged. (by @grandizzy, [#473](https://github.com/tempoxyz/mpp-go/pull/473))
- Client.Do, NewHTTPClient and NewHTTPTransport share one payment Transport, and building a Transport on top of another payment Transport now fails at construction instead of on the first request. (by @brendanjryan, [#460](https://github.com/tempoxyz/mpp-go/pull/460))
- Add typed amounts and addresses at the request boundary; the wire format stays strings. `mpp.Amount` holds atomic base units parsed once from ASCII digits (`mpp.ParseAtomic`, `mpp.ParseDecimal`, `mpp.NewAmount`) into a big integer, optionally with its decimals, and converts to another unit scale only explicitly with `FloorToDecimals`, which rounds down (14999 base units at 6 decimals is 1 cent). `tempo.Address` is a validated address that compares case-insensitively and prints checksummed. `tempo.ChargeRequest.Terms` and `Transfers` return a request's amount, currency, recipient and splits as these types. The Tempo charge server and client and the Stripe charge now use them instead of per-call string and `big.Int` conversions, and the duplicate decimal and atomic parsers in the Tempo client policy, Stripe request parser, spending limits and proof check are gone. `mpp.ParseAmount` and the `ChargeRequest` string fields keep working. (by @brendanjryan, [#466](https://github.com/tempoxyz/mpp-go/pull/466))

## `github.com/tempoxyz/mpp-go@0.15.2`

### Patch Changes

- Fixed Tempo charge recovery to return `verification-failed` when a hash payment already counted the mined transfer, as mppx does. Ordinary replays still return `invalid-challenge`. (by @brendanjryan, [#454](https://github.com/tempoxyz/mpp-go/pull/454))
- Stopped an outer MCP client payment layer from paying after an inner layer refused to pay (a decline, an origin refusal or no compatible method). (by @grandizzy, [#452](https://github.com/tempoxyz/mpp-go/pull/452))
- Changed the HTTP `client.Transport` and the MCP client to send the same Credential again when a server answers it with `payment-outcome-unknown`, as mppx does, except one the caller attached or a push Credential. Neither pays another Challenge for that request, and both return the unknown outcome with the Credential when no payment settles. (by @brendanjryan, [#459](https://github.com/tempoxyz/mpp-go/pull/459))

## `github.com/tempoxyz/mpp-go@0.15.1`

### Patch Changes

- Fixed Tempo push payments that presented a transaction hash before confirmation. Added an expiry reason to HTTP errors for expired offers while preserving the no-method error match. (by @brendanjryan, [#455](https://github.com/tempoxyz/mpp-go/pull/455))

## `github.com/tempoxyz/mpp-go@0.15.0`

### Minor Changes

- Removed the deprecated APIs whose counterparts mppx removed: the combined `Verify` intent hook, `Mpp.VerifyCredential`, `ChallengeRebuilder`, the Tempo server's `ZoneCredentialGrace` and the MCP client's `OnPaymentRequired`. `server.NewIntent` now requires a `Broadcast` hook, with `Validate` optional, as mppx's `Method.toServer`.
- | Removed | Use |
- | --- | --- |
- | `server.IntentHooks.Verify`, `server.VerifyFunc` | `server.IntentHooks.Broadcast` (a `server.BroadcastFunc`, same signature), with an optional `Validate` |
- | `(*server.Mpp).VerifyCredential` | `(*server.Mpp).BroadcastCredential` |
- | `server.ChallengeRebuilder` (`RebuildChallengeOnFailure`) | Nothing: the retry Challenge is always the original one |
- | `tempo/server` `Config.ZoneCredentialGrace`, `IntentConfig.ZoneCredentialGrace` | `CredentialGrace` |
- | `tempo/server` `MaxZoneCredentialGrace` | `MaxCredentialGrace` |
- | `mcp/client` `Config.OnPaymentRequired`, the `OnPaymentRequired` type | `Config.OnChallenge`: return an error wrapping `ErrPaymentDeclined` to decline, or `(nil, nil)` to pay |
- | `mcp/client` `WithOnPaymentRequired` | `WithOnChallenge` (`nil` pays without asking) | (by @brendanjryan, [#449](https://github.com/tempoxyz/mpp-go/pull/449))

### Patch Changes

- Raised the Tempo charge server's sponsor gas cap for transactions that carry a key authorization from 8,000,000 to 15,000,000, and scaled their default total fee budget with it (from 5e16 to 3.75e17, the same budget per unit of gas), so a fee payer accepts the first payment from a Tempo ID access key (about 9.7M gas). An explicit `FeePayerPolicy.MaxTotalFee` still replaces the default. (by @brendanjryan, [#444](https://github.com/tempoxyz/mpp-go/pull/444))
- Fixed `pkg/mcp/jsonrpc` to read a Credential from a request's root-level `_meta` (new `Request.RootMeta`) and to ignore one sent on a notification (a decoded message with no `id` member; a `Request` built in Go is still paid), and servers to bind a Challenge's hex `currency` and `recipient` to the route case-insensitively, as mppx does. The Tempo charge server now fails verification, rather than refusing as replayed, a transaction that reverted onchain before broadcast (with `Details["revertedTransaction"]`) or whose receipt names another hash. (by @brendanjryan, [#451](https://github.com/tempoxyz/mpp-go/pull/451))

## `github.com/tempoxyz/mpp-go@0.14.1`

### Patch Changes

- The Stripe charge server now writes each step of a Credential's charge record (reserve, release, pending, served) as one atomic `Update` of the record's key, as mppx does. A success is recorded as served in the same key instead of a separate `:served` key, a reservation whose lease ran out is rewritten as pending, an expired record is replaced by a new reservation, and the default in-memory store deletes pending and reserved records once they expire. (by @brendanjryan, [#446](https://github.com/tempoxyz/mpp-go/pull/446))
- Changed the Stripe charge server to answer a Credential whose refusal Stripe replays for an earlier request, such as a decline, as a replayed Credential (invalid-challenge, "Payment has already been processed") instead of a verification failure, as mppx does.
- Changed the HTTP client Transport and the MCP client to create a new Credential when a 402 offers again the Challenge the last request answered, as mppx's clients do, instead of sending the rejected Credential again. A Credential is still sent again only after payment-expired, for a push Credential, or (over HTTP) for a paid HEAD request. A declined Stripe card paid through the client now ends as `stripe.card_declined` instead of a replayed Credential. (by @brendanjryan, [#445](https://github.com/tempoxyz/mpp-go/pull/445))

## `github.com/tempoxyz/mpp-go@0.14.0`

### Minor Changes

- Added `pkg/store`, mppx's shared `Store` interface with TTL puts, atomic `Update` and replay claims, implemented by `MemoryStore`, `redisstore` and `sqlstore`, which store values put with a TTL in mppx's `mppx:expiring` record and keep values put without one or written by `Update` forever, as mppx does; `tempo.Store` and related types became aliases of it. Breaking: `Store.Put` took a variadic `store.PutOptions`, so custom stores must add the parameter. (by @brendanjryan, [#424](https://github.com/tempoxyz/mpp-go/pull/424))
- Breaking: `redisstore.Store` now needs a Redis user and any proxy in front of it to allow EVAL and EVALSHA, which `Update` runs for the Tempo charge's broadcast records and lost-response recovery. Replay claims on an unused key are a plain `SET NX`, and claims the Tempo charge keeps forever get no Redis expiry, so `volatile-*` eviction policies never drop them. (by @brendanjryan, [#424](https://github.com/tempoxyz/mpp-go/pull/424))
- Breaking: the base `store.Store` (and `tempo.Store`) now has only mppx's `Get`, `Put` and `Delete`: removed `PutIfAbsent`, `store.ExpiringStore` and `tempo.ExpiringStore` with `PutIfAbsentUntil` (claim replay keys with `store.TryClaim` and `store.ReleaseClaim`, and use `AtomicStore.Update` for other read-modify-writes), `tempo.ExpiringPutStore` with the `PutUntil` method of `MemoryStore`, `redisstore.Store` and `sqlstore.Store` (call `Put` with `store.PutOptions{TTL: ...}`), and `redisstore.New`'s ignored `ttl` parameter (call `redisstore.New(client)`). The Tempo charge server's `Config.Store` and `IntentConfig.Store` must now implement `tempo.AtomicStore` (every built-in store does), and it claims replay keys with `store.TryClaim`, as mppx's charge server does; replay keys written by earlier releases still count as used. The Stripe charge server's `Config.Store` is a `store.AtomicStore`. (by @brendanjryan, [#424](https://github.com/tempoxyz/mpp-go/pull/424))
- Added `Config.Store` to the Stripe charge server, which records each Credential's charge so that sending the same Credential again after an unknown outcome recovers Stripe's result and pays for the request once. A recovered charge sent the `mpp_sdk` metadata its first create was sent with. (by @brendanjryan, [#431](https://github.com/tempoxyz/mpp-go/pull/431))

## `github.com/tempoxyz/mpp-go@0.13.12`

### Patch Changes

- The HTTP Transport now fails with a `*ChallengesRejectedError` (unwrapping to `*PaymentLimitExceededError` or the `WithAuthorize` error) when `WithMaxPayment` or `WithAuthorize` refuses the selected offer, instead of paying a later offer, as mppx does. (by @brendanjryan, [#441](https://github.com/tempoxyz/mpp-go/pull/441))

## `github.com/tempoxyz/mpp-go@0.13.11`

### Patch Changes

- Refused a pull credential whose Challenge has a body digest and a `methodDetails.memo` other than the Challenge's attribution memo, matching mppx. A route that sets `Memo` and receives a request body no longer accepts pull credentials. (by @brendanjryan, [#406](https://github.com/tempoxyz/mpp-go/pull/406))
- The HTTP `Transport` now refuses a Challenge whose `digest` is not the SHA-256 digest of the request body it would pay for, before any approval or Credential, and pays a later offer that matches instead. (by @brendanjryan, [#437](https://github.com/tempoxyz/mpp-go/pull/437))
- Stopped automatic retries after a sent Stripe Credential received a payment-expired response. (by @brendanjryan, [#389](https://github.com/tempoxyz/mpp-go/pull/389))
- Added `OnChallenge` to the MCP client's `Config` and a per-call `WithOnChallenge`, matching the HTTP client's `OnChallengeFunc`: return a Credential to send it, `(nil, nil)` to pay with the method's Credential, or an error wrapping `ErrPaymentDeclined` to decline. Deprecated `OnPaymentRequired` and `WithOnPaymentRequired`, which still work. (by @brendanjryan, [#420](https://github.com/tempoxyz/mpp-go/pull/420))
- Stopped the MCP client from paying a new Challenge after a sent Credential received a payment-outcome-unknown answer. The call now returns a `*mcpclient.ReconciliationError` holding the sent Credential, as the HTTP Transport returns a `*client.PaymentOutcomeUnknownError`. (by @brendanjryan, [#435](https://github.com/tempoxyz/mpp-go/pull/435))
- Added a stable `Code` to `mpp.PaymentError`, derived from its problem type by `ErrorType.Code` and sent as the problem details `code` member, with `credential_replayed` for a replayed Credential. Added `mpp.ErrorCode(err)` to read the code of the first `PaymentError` in an error chain. (by @brendanjryan, [#421](https://github.com/tempoxyz/mpp-go/pull/421))
- Fixed Tempo charge server verification of zero-amount proof Credentials signed by an access key that the chain has not registered yet (TIP-1165 pre-authorized signatures). (by @brendanjryan, [#404](https://github.com/tempoxyz/mpp-go/pull/404))
- A payment `Transport` now refuses to send through another payment `Transport`, directly (an error from `NewHTTPTransport`, `NewHTTPClient` or `Client.Do` with `WithHTTPClient` of a payment client) or through a wrapping `http.RoundTripper` (an error from `RoundTrip` before the request is sent). Previously the inner Transport paid with its own options before the outer one applied its spending limits and hooks. (by @brendanjryan, [#440](https://github.com/tempoxyz/mpp-go/pull/440))
- Split the Tempo charge server into smaller files by responsibility. There is no API or behavior change. (by @brendanjryan, [#439](https://github.com/tempoxyz/mpp-go/pull/439))
- A failed Stripe charge became caused by a `*chargeserver.ChargeError` with a `Code`, an `Outcome` and Stripe's fields, and a refusal was answered as verification-failed with that code and a fixed detail instead of Stripe's message. Only a 4xx with a readable Stripe error counted as a refusal; any other failure or a PaymentIntent that may still charge became payment-outcome-unknown. (by @brendanjryan, [#422](https://github.com/tempoxyz/mpp-go/pull/422))
- Changed the Stripe charge server to reject a Credential whose PaymentIntent request is still in flight for the same idempotency key (a Stripe idempotency conflict) as an invalid Challenge instead of a verification failure, so clients stop retrying it, as mppx does. (by @brendanjryan, [#408](https://github.com/tempoxyz/mpp-go/pull/408))
- The Tempo charge client now pays a charge only when its `currency` is a TIP-20 token address, as the Tempo charge spec requires. It refuses any other before the payment policy runs or anything is signed, and `CanHandleChallenge` skips it so a transport can pay another offer. (by @brendanjryan, [#438](https://github.com/tempoxyz/mpp-go/pull/438))
- The module no longer requires `github.com/jackc/pgx/v5`, `modernc.org/sqlite` or `github.com/alicebob/miniredis/v2`, which only its tests used. (by @brendanjryan, [#433](https://github.com/tempoxyz/mpp-go/pull/433))

## `github.com/tempoxyz/mpp-go@0.13.10`

### Patch Changes

- `ParseChallenge` read auth-param names as tokens (RFC 9110 `1*tchar`), so a Payment Challenge with an extension auth-param whose name contains a tchar such as `.` or `~` parsed instead of failing, as in mppx. (by @brendanjryan, [#423](https://github.com/tempoxyz/mpp-go/pull/423))
- Added `Challenge.IsSamePayment`, which reports whether a freshly issued Challenge asks for the payment a payer approved, ignoring the ID, expiry, issuance-only opaque metadata (such as `_mpp_nonce`) and Tempo session snapshots, as mppx's `Challenge.isSamePayment` does. (by @brendanjryan, [#402](https://github.com/tempoxyz/mpp-go/pull/402))
- Added `PrepareBroadcast` and `SimulateBeforeBroadcast` to the Tempo charge server, to receive a transaction's exact final bytes before broadcast and to skip pre-broadcast simulations of payer-funded transactions (sponsored transactions always simulate). A reverted receipt for the final transaction now fails with `Details["revertedTransaction"]` set to its hash. (by @brendanjryan, [#411](https://github.com/tempoxyz/mpp-go/pull/411))
- Added prices, payment methods and retry instructions to HTTP 402 problem hints, covering every offered Challenge, as mppx does. Other 402 problems without a hint now say how to recover without paying twice. (by @brendanjryan, [#405](https://github.com/tempoxyz/mpp-go/pull/405))
- Challenges and Credentials rejected a digest that did not start with `sha-256=` when parsed, decoded from JSON, created or formatted, as mppx does. (by @brendanjryan, [#428](https://github.com/tempoxyz/mpp-go/pull/428))
- Raised the sponsored gas limit to 8 million for fee-payer transactions that carry an inline key authorization. Other transactions keep the 2 million limit. (by @brendanjryan, [#407](https://github.com/tempoxyz/mpp-go/pull/407))
- Added `mpp.PaymentStage` and `mpp.WithPaymentStage`: the error a `PaymentFailed` hook receives now names the verification step that raised it (such as `simulateTempoTransaction` or `sendRawTransaction` for Tempo charges), like the `stage` of mppx's `payment.failed`. (by @brendanjryan, [#409](https://github.com/tempoxyz/mpp-go/pull/409))
- Added `server.ChallengeRebuilder`: a method that opts in gets a retry Challenge built from its requests again without the Credential after it rejects one, as mppx's `rebuildChallengeOnFailure` does. A rebuild that fails or takes longer than 2 seconds falls back to the original Challenge. (by @brendanjryan, [#403](https://github.com/tempoxyz/mpp-go/pull/403))
- Added `tempo.ExpiringPutStore`, an optional `PutUntil` that stores a value with an expiry, implemented by `MemoryStore`, `redisstore.Store` and `sqlstore.Store`. With `ExpireReplayKeys`, the Tempo charge now writes the Receipt it keeps for recovering a lost response with its recovery window as that expiry. (by @brendanjryan, [#419](https://github.com/tempoxyz/mpp-go/pull/419))

## `github.com/tempoxyz/mpp-go@0.13.9`

### Patch Changes

- When the HTTP Transport refuses every offered Challenge before paying (spending limits or origin checks), it now returns `*client.ChallengesRejectedError`, whose message names each refused Challenge and why, for example `Rejected: tempo.charge: currency 0x20C0… on eip155:42431 is not one of the client's currencies: 0x20c0…74BE on eip155:42431`. It unwraps to each refusal, so `errors.Is(err, client.ErrPaymentLimitExceeded)` still matches. `*PaymentLimitExceededError` messages now name the refused currency, network or amount. Server-provided values are sanitized and truncated. The README quick start now uses the same server and client programs as the mpp.dev Go quickstart and runs `go mod tidy` before `go run .`. (by @brendanjryan, [#417](https://github.com/tempoxyz/mpp-go/pull/417))

## `github.com/tempoxyz/mpp-go@0.13.8`

### Patch Changes

- Changed the HTTP client and the MCP client middleware to stop after a payment-expired answer to a Credential they sent, instead of paying the fresh Challenge it offers, since the expired Credential may already have settled. The HTTP client returns the 402 and the MCP client returns a `ReconciliationError` holding the sent Credential, and either resends that Credential when it selects the same Challenge again. (by @brendanjryan, [#413](https://github.com/tempoxyz/mpp-go/pull/413))

## `github.com/tempoxyz/mpp-go@0.13.7`

### Patch Changes

- `ParseCredential` and the MCP transport rejected a Credential whose Challenge echo had no `realm` (an empty realm was still accepted), as mppx does. The HTTP client returned the `402` instead of paying again when the caller's own Credential had no realm. (by @brendanjryan, [#410](https://github.com/tempoxyz/mpp-go/pull/410))

## `github.com/tempoxyz/mpp-go@0.13.6`

### Patch Changes

- Logged the cause of every 500 internal payment error through `log/slog`, and warned from the Tempo server's `New` when `Config.Recipient` is empty. `server.New` without a secret now names `MPP_SECRET_KEY`, and Tempo client policy errors carry their prefix once and give amounts in display and base units. (by @brendanjryan, [#414](https://github.com/tempoxyz/mpp-go/pull/414))
- Fixed the Tempo charge client to pay an unsponsored transaction's fee in the payer's fee-token preference, read from the fee manager, when one is set and no `FeeToken` is configured, as mppx does. Before, it set the charge currency and overrode the preference. A preference that cannot be read keeps the earlier choice; access keys keep the charge currency. (by @brendanjryan, [#401](https://github.com/tempoxyz/mpp-go/pull/401))
- Changed the client's spending approval for a payment that adds a fee (a Tempo Zone withdrawal) to run again when a retry of the same Challenge pays anew with a higher fee than the one approved, so `WithMaxPayment` and `WithAuthorize` see the new total. (by @brendanjryan, [#400](https://github.com/tempoxyz/mpp-go/pull/400))

## `github.com/tempoxyz/mpp-go@0.13.5`

### Patch Changes

- Local fee payers defaulted to OUSD, the chain's default currency, then pathUSD as fee tokens, and picked the first whose balance covered the gas budget, falling back to pathUSD rather than OUSD as mppx does. Clients paying their own gas switched to another default fee token when their balance of the payment currency did not cover the amount plus gas. (by @brendanjryan, [#384](https://github.com/tempoxyz/mpp-go/pull/384))

## `github.com/tempoxyz/mpp-go@0.13.4`

### Patch Changes

- `DefaultCurrencyForChain` returned pathUSD instead of AlphaUSD on Moderato and other non-mainnet chains, matching mppx and pympp, because the Moderato faucet stopped sending AlphaUSD. (by @brendanjryan, [#397](https://github.com/tempoxyz/mpp-go/pull/397))

## `github.com/tempoxyz/mpp-go@0.13.3`

### Patch Changes

- Added NewHTTPClient and MaxAmountAnyCurrency for Tempo charge clients. (by @brendanjryan, [#395](https://github.com/tempoxyz/mpp-go/pull/395))
- Added checks that build the client and server quickstarts in separate Go modules. (by @brendanjryan, [#394](https://github.com/tempoxyz/mpp-go/pull/394))
- Updated the Go quickstarts to install the packages they import and check setup and response errors. (by @brendanjryan, [#393](https://github.com/tempoxyz/mpp-go/pull/393))
- Added ChargeFunc for fixed-price HTTP handlers and PaymentFromRequest for reading the Credential and Receipt together. (by @brendanjryan, [#396](https://github.com/tempoxyz/mpp-go/pull/396))
- Updated the Go and Node setup actions and the release tooling used to verify and publish the SDK. (by @brendanjryan, [#392](https://github.com/tempoxyz/mpp-go/pull/392))
- Raised the minimum Go version to 1.26.12 for standard library security fixes. Updated the Go SDK and test dependencies together, including go-ethereum 1.17.11 and the MCP Go SDK 1.9.1. (by @brendanjryan, [#390](https://github.com/tempoxyz/mpp-go/pull/390))

## `github.com/tempoxyz/mpp-go@0.13.2`

### Patch Changes

- Challenge parsing rejected quoted values containing control characters and a Payment scheme followed by anything but a space, matching mppx. Formatting a challenge with control characters failed. (by @brendanjryan, [#385](https://github.com/tempoxyz/mpp-go/pull/385))

## `github.com/tempoxyz/mpp-go@0.13.1`

### Patch Changes

- Bumped `github.com/tempoxyz/tempo-go` to v0.8.1. Errors from tempo-go's `pkg/client` no longer include the RPC URL's path or query, only its scheme and host. (by @brendanjryan, [#383](https://github.com/tempoxyz/mpp-go/pull/383))
- Stopped the client from paying a new Challenge when a paid `HEAD` retry gets a 402 with no problem details. A `HEAD` response has no body to report `invalid-challenge`, so the client returns the 402 instead of paying twice. (by @brendanjryan, [#378](https://github.com/tempoxyz/mpp-go/pull/378))
- Rejected Tempo proof credentials signed by the source account's own key once that account has a config commitment, as mppx does: registering a TIP-1107 config retires the root key. A commitment that cannot be read rejects the proof with a verification failure ("failed to fetch config commitment") rather than a signature mismatch. (by @brendanjryan, [#382](https://github.com/tempoxyz/mpp-go/pull/382))
- Returned a replayed-credential error (`invalid-challenge`) instead of `verification-failed` when Stripe reports an idempotently replayed PaymentIntent, so clients stop instead of paying the fresh Challenge, as in mppx. (by @brendanjryan, [#378](https://github.com/tempoxyz/mpp-go/pull/378))
- Fixed the Tempo client starting a second Zone withdrawal when a retry's Challenge changed terms (such as its amount) for the same recipient while an earlier withdrawal was still unresolved; it now fails with `ZoneSettlementPendingError` naming the earlier Challenge, as mpp-rs does. A Challenge from another known origin is not held back, and is still paid on Tempo when it expires too soon for a Zone withdrawal. A retry the Zone cannot pay, such as a pull-only Challenge, is held back too rather than paid on Tempo, and is approved by `WithAuthorize` and `WithMaxPayment` while the Transport selects an offer, so a refusal moves on to the next offer. (by @brendanjryan, [#381](https://github.com/tempoxyz/mpp-go/pull/381))
- Counted the Zone withdrawal fee in `client.WithMaxPayment` and `client.WithAuthorize` checks for Zone-funded Tempo charges, read just before the withdrawal is sent, as mppx does. (by @brendanjryan, [#379](https://github.com/tempoxyz/mpp-go/pull/379))

## `github.com/tempoxyz/mpp-go@0.13.0`

### Minor Changes

- The Tempo charge server's grace for credentials presented after their challenge expired now covers `hash` credentials as well as `zone` ones, as in mppx: set it with the new `CredentialGrace` field of `Config` and `IntentConfig` (`ZoneCredentialGrace` is deprecated and still sets it when `CredentialGrace` is zero; `MaxCredentialGrace` replaces `MaxZoneCredentialGrace`). A late `hash` credential is accepted only for a transaction mined before the challenge expired, and only for a challenge carrying the expiry grace marker this release issues (`_mppx_expiry_grace` is now issued as `2`; zone credentials still accept the earlier `1`). With `ExpireReplayKeys`, transaction hash claims for such a challenge are kept through the longest grace. The HTTP `Transport` no longer pays again when a 402 offering a new challenge answers a push (`hash` or `zone`) credential it sent: it returns a `*client.PaymentOutcomeUnknownError` whose new `TransactionHash` field names the payment to reconcile (also set when a request carrying a push credential fails without a response or is answered with payment-outcome-unknown). A 402 without a new challenge is still returned.
- Before setting `CredentialGrace`, upgrade every replica that shares the secret and replay Store, as mppx requires: an earlier release refuses a late zone credential for a Challenge marked `2` and, with `ExpireReplayKeys`, holds a hash claim only ten minutes past the expiry. If `ZoneCredentialGrace` is already set, turn it off on every replica for the rollout (or a rollback) and back on after, or a late zone credential reaching a replica not yet upgraded is refused. (by @brendanjryan, [#363](https://github.com/tempoxyz/mpp-go/pull/363))
- Tempo charge servers now answer a paid Credential sent again for the same `GET` or `HEAD` request, or a request whose Challenge binds its body digest, with the original Receipt once instead of settling again, so a client whose response was lost can recover it. A recovered request does not call `PaymentSucceeded` again, and a route request with a verified identity is never recovered. (by @brendanjryan, [#361](https://github.com/tempoxyz/mpp-go/pull/361))

### Patch Changes

- Changed the Tempo charge server to require, for a transaction credential answering a Challenge with a body digest, that the primary transfer carry the Challenge's attribution memo (unless the request sets `methodDetails.memo`), as mppx does: the transaction is then what binds the payment to that request body. (by @brendanjryan, [#364](https://github.com/tempoxyz/mpp-go/pull/364))
- Tempo charge servers rejected push (hash, Zone) and proof credentials with `invalid-challenge` for a Challenge without a nonce, as mppx does, so with `WithChallengeNonce(false)` or custom-issued Challenges lacking `_mpp_nonce` they accepted only pull (transaction) credentials. A Zone withdrawal whose memo isn't bound to the Challenge failed with `verification-failed` instead of being treated as a replayed credential.
- Before upgrading a server that issues Challenges without a nonce, turn the nonce on with its current release (drop `WithChallengeNonce(false)`, or add `_mpp_nonce` to custom-issued Challenges), keep its modes and Zones unchanged, and wait until its nonce-less Challenges expire, plus `ZoneCredentialGrace` on routes that accept Zones. Changing modes or Zones instead rejects outstanding hash and Zone credentials at once, as both are part of the HMAC-bound request, and an upgraded server rejects a hash, Zone or proof credential for any Challenge issued without a nonce, even after the payer has paid. (by @brendanjryan, [#366](https://github.com/tempoxyz/mpp-go/pull/366))
- Parsed a Payment challenge listed after or before other schemes in one `WWW-Authenticate` header, accepted and wrote an empty `realm`, and rejected Credential challenge echoes whose fields are not strings, as mppx does. (by @brendanjryan, [#375](https://github.com/tempoxyz/mpp-go/pull/375))
- Updated the hash-credential grace tests to issue challenges with a nonce. No library behavior changed. (by @brendanjryan, [#377](https://github.com/tempoxyz/mpp-go/pull/377))
- Required an attribution memo bound to the Challenge on unsponsored `transaction` credentials for Tempo charges without `methodDetails.memo`. (by @brendanjryan, [#362](https://github.com/tempoxyz/mpp-go/pull/362))
- Fixed the client `Transport` keeping a stale Payment credential in `Authorization` or `Payment-Authorization` when it pays a new Challenge that selects the other field: it now drops the Payment members of both fields before attaching the new credential, as mppx does. Other values in the field the Challenge does not select, such as a Bearer token, are kept unchanged, and `mpp.SplitAuthenticate` now starts a new scheme at a bare scheme token but not at an auth-param with whitespace before its `=`. (by @brendanjryan, [#365](https://github.com/tempoxyz/mpp-go/pull/365))

## `github.com/tempoxyz/mpp-go@0.12.4`

### Patch Changes

- Added the Stripe `charge` method: `pkg/stripe/server` confirms a Shared Payment Token as a Stripe PaymentIntent, with optional Stripe Connect settlement, and `pkg/stripe/client` pays a Stripe Challenge with an SPT. Composed routes leave out an offer its method can't charge (`server.ErrOfferUnavailable`), such as a Stripe amount below Stripe's minimum. (by @brendanjryan, [86ee5b1](https://github.com/tempoxyz/mpp-go/commit/86ee5b1))

## `github.com/tempoxyz/mpp-go@0.12.3`

### Patch Changes

- Rejected non-RFC 3339 challenge `expires` in ParseChallenge and FormatChallenge, and bounded unsponsored Tempo charge transaction `validBefore` by the challenge `expires`. (by @brendanjryan, [#360](https://github.com/tempoxyz/mpp-go/pull/360))

## `github.com/tempoxyz/mpp-go@0.12.2`

### Patch Changes

- `ParseCredential` rejects a credential whose `source` is present but not a string (including `null`), as mppx does, instead of converting it to text. (by @brendanjryan, [#368](https://github.com/tempoxyz/mpp-go/pull/368))
- Added `ChargeParams.Intent`, so `Charge`, `ChargeMiddleware`, `Compose` and `ComposeMiddleware` serve offers of any intent the method provides, such as `session`, alongside charge offers on one route. (by @brendanjryan, [#369](https://github.com/tempoxyz/mpp-go/pull/369))
- Added route identity verifiers: `ChargeParams.Identity` checks a request's identity before the HTTP payment flow issues a Challenge or reads a Credential, answering a rejection with 401, 403 or 503 as mppx does. `AnyOf` accepts any of several proofs, and handlers read verified values with `IdentityValueFromContext`. (by @brendanjryan, [#370](https://github.com/tempoxyz/mpp-go/pull/370))

## `github.com/tempoxyz/mpp-go@0.12.1`

### Patch Changes

- Added `PaymentError.WithRetryAfter`, so servers can send a `Retry-After` header telling clients when to retry a temporary payment failure. (by @brendanjryan, [#351](https://github.com/tempoxyz/mpp-go/pull/351))

## `github.com/tempoxyz/mpp-go@0.12.0`

### Minor Changes

- Changed the output format of `ComputeBodyDigest` to RFC 9530's `sha-256=:<base64>:`; verification still accepted the old colonless form. Unpaid 402 responses gained an `application/problem+json` body, and receipts preserved parsed timestamps and omitted milliseconds for whole-second timestamps.
- Before you upgrade any replica to this release, run 0.8.0 or later on every replica: 0.7.0 and earlier rejected the new digests. (by @brendanjryan, [#353](https://github.com/tempoxyz/mpp-go/pull/353))

### Patch Changes

- Fixed `ParseChallenge` to reject unquoted auth-param values that are empty or not tokens, as mppx does. (by @brendanjryan, [#342](https://github.com/tempoxyz/mpp-go/pull/342))
- Added client spending options that work with any payment method, as mppx's `maxPayment` and `authorize`: `client.WithMaxPayment` caps each payment per network and asset, and `client.WithAuthorize` approves each payment from its `Requirement`, both before any Credential is created; a refusal fails with `*client.PaymentLimitExceededError` or the hook's error. (by @brendanjryan, [#356](https://github.com/tempoxyz/mpp-go/pull/356))
- Updated the Dependabot auto-merge workflow to the current shared mpp-tools workflow. (by @brendanjryan, [#352](https://github.com/tempoxyz/mpp-go/pull/352))
- Tempo charge servers rejected hash (push) credentials for a challenge with `methodDetails.feePayer` true and stopped advertising sponsorship on push-only routes; the Tempo client stopped pushing for a sponsored challenge, and still paid one from a Zone.
- Before upgrading, drain outstanding sponsored Challenges: wait past their expiry, plus `ZoneCredentialGrace` on routes that accept Zones. An upgraded server rejects a hash credential for a sponsored Challenge an older server issued, and on a sponsored push-only route also a Zone credential (its Challenge no longer matches the route), after the payer has already sent its transfer or withdrawal. Upgrading every replica at once does not avoid this. (by @brendanjryan, [#357](https://github.com/tempoxyz/mpp-go/pull/357))
- Linked the package documentation to mpp.dev/sdk/go. (by @brendanjryan, [#349](https://github.com/tempoxyz/mpp-go/pull/349))
- Linked the client, server and tempo package docs to mpp.dev/sdk/go. (by @brendanjryan, [#350](https://github.com/tempoxyz/mpp-go/pull/350))
- Fixed Tempo charge servers to accept a push (hash) payment batched with payments for other challenges of the same realm, counting a split without this challenge's attribution memo only when the source's transfers pay no other challenge. Fixed Tempo charge clients to pay a challenge with `methodDetails.memo` by pull and to refuse a hash or Zone payment for it. (by @brendanjryan, [#347](https://github.com/tempoxyz/mpp-go/pull/347))
- Added `server.WithPreviousSecretKeys` (and `VerifyParams.PreviousSecretKeys`) so Challenges issued before a secret rotation still verify, as mppx's secret key list does. Added HTTPS-only mode, mppx's `requireHttps`: `server.WithRequireHTTPS` answers plain-HTTP payment requests with 400 and no Challenge, `client.WithRequireHTTPS` refuses to pay for a non-HTTPS, non-loopback URL with `client.ErrHTTPSRequired`, and both default to the `MPP_REQUIRE_HTTPS` environment variable. (by @brendanjryan, [#355](https://github.com/tempoxyz/mpp-go/pull/355))
- Servers now order their 402 offers by the request's `Accept-Payment` q-values and drop offers it gives `q=0` or does not match, as mppx does; a missing or malformed header, or one that accepts no offer, still returns every offer in server order. (by @brendanjryan, [#354](https://github.com/tempoxyz/mpp-go/pull/354))

## `github.com/tempoxyz/mpp-go@0.11.0`

### Minor Changes

- Aligned servers and clients with the core and Tempo charge specifications: replays now get 402 invalid-challenge with a fresh Challenge, Challenges carry a 16-byte `_mpp_nonce` (`_mppx_nonce` still verifies), credentials are checked in the specified order with multiple credentials rejected as 400 and unselected or bare ones ignored, and `VerifyOrChallenge` refuses secrets under 32 bytes. Tempo servers enforce a new `methodDetails.memo` (`ChargeParams.Memo`) on the primary transfer, and routes that set it accept only pull (transaction) payments: push is dropped from their `supportedModes`, hash credentials are refused, and `Memo` with push-only `SupportedModes` is a configuration error. Push (hash) payments must still carry the Challenge's attribution memo, while pull payments may carry it, another memo or none, but never an attribution memo for another realm or Challenge. An `OnChallenge` hook returning `client.ErrPaymentDeclined` before the method runs now returns the 402 without paying. The HTTP and MCP clients no longer pay a fresh Challenge that answers a sent Credential with invalid-challenge: the MCP client returns a `ReconciliationError` holding the sent Credential. Tempo servers now reject a pull (transaction) credential whose transaction is already on chain before their own broadcast with verification-failed, as mppx does, instead of settling it from its receipt, unless the server broadcast that transaction itself for the same Challenge: it records each broadcast in the replay Store first, so a retry after an unknown outcome, a receipt timeout or a failed replay store write settles the landed transaction once. (by @brendanjryan, [#316](https://github.com/tempoxyz/mpp-go/pull/316))

### Patch Changes

- Added `SpendingLimitExceededError` and `InsufficientBalanceError` to the Tempo charge client. The client now returns one of them, instead of signing, when the gas estimate before signing reverts because the access key's spending limit or the account's balance cannot cover the payment. (by @brendanjryan, [#339](https://github.com/tempoxyz/mpp-go/pull/339))
- Payment retries stopped creating a Credential once the call's context was canceled, such as during `OnPaymentRequired` approval. A cancel after a pending settlement now returns the cause joined with the pending error. (by @brendanjryan, [#330](https://github.com/tempoxyz/mpp-go/pull/330))
- Raised the minimum Go version to 1.26.11. (by @horsefacts, [#317](https://github.com/tempoxyz/mpp-go/pull/317))
- Zone clients paid from a Zone whose RPC redacts the outbox's `WithdrawalRequested` event from receipts, deriving the sender tag from the outbox's `lastFallbackNonce`; a failed read of it is retried with the challenge without withdrawing again. `ZoneSettlementPendingError` gained `SenderTags`, every candidate tag, with `SenderTag` empty when more than one remains. (by @brendanjryan, [#338](https://github.com/tempoxyz/mpp-go/pull/338))
- Prevented duplicate Zone payments when a previous withdrawal remains unresolved, went out late or settled after its challenge's redemption window: matching challenges now fail closed until the caller reconciles it. Added `Method.ResetZoneWithdrawal` to permit a new payment after manual reconciliation, `Method.ZoneWithdrawalTransactionHash`, and `ZoneSettlementPendingError.TransactionHash`. (by @brendanjryan, [#329](https://github.com/tempoxyz/mpp-go/pull/329))

## `github.com/tempoxyz/mpp-go@0.10.1`

### Patch Changes

- Changed `ParseChallenge` to read a backslash in a quoted auth-param as an RFC 9110 quoted-pair, so `realm="a\u2014b"` parses as `au2014b`, and made `FormatChallenge` reject characters above U+00FF in every auth-param but `description`, which keeps its `\uXXXX` escape. A server whose realm holds such a character can no longer issue HTTP Challenges (each 402 becomes a 500), so change it to an ASCII realm before upgrading. Made clients refuse to pay a Challenge from an older server that escaped an ID-bound auth-param as `\uXXXX` (`Challenge.LegacyUnicodeEscape`), before signing or broadcasting anything, and fail with `mpp.ErrLegacyUnicodeEscapedChallenge` when no other Challenge is payable. (by @brendanjryan, [#331](https://github.com/tempoxyz/mpp-go/pull/331))
- Prevented duplicate Zone payments when an unresolved withdrawal outlives its challenge's redemption window. (by @brendanjryan, [#337](https://github.com/tempoxyz/mpp-go/pull/337))
- `B64Decode`, and so Challenge, Credential and Payment-Receipt parsing, started rejecting characters outside the base64url alphabet, including the CR and LF that `encoding/base64` skipped. Challenge parsing and formatting rejected a request that decoded to JSON `null`, matching mppx, and the HTTP client returned a 402 unpaid when a credential the caller set could not be parsed. (by @brendanjryan, [#333](https://github.com/tempoxyz/mpp-go/pull/333))
- `ParseCredential` started requiring the value to be exactly `Payment` followed by one base64url token, as mppx does, and its errors no longer quote the value. The HTTP client returned a 402 to the caller, without paying again, when a credential the caller set could not be parsed. (by @brendanjryan, [#336](https://github.com/tempoxyz/mpp-go/pull/336))

## `github.com/tempoxyz/mpp-go@0.10.0`

### Minor Changes

- Added Zone payments to the Tempo charge method, as in mppx: servers accept them with `Config.Zones` or `ChargeParams.Zones` and verify `zone` credentials against the Zone portal's settlement on Tempo, and clients pay from a Zone balance with `Config.Zone`. One payment intent never makes two withdrawals: a retried or new challenge for the same terms resumes the pending withdrawal (or fails with `ZoneSettlementPendingError`), the HTTP and MCP clients retry the same challenge while it settles, `ZoneCredentialGrace` lets servers accept a zone credential settled before its challenge expired, hash credentials never redeem a Zone portal's transfers, and the withdrawal fee counts against `PaymentPolicy` limits. (by @brendanjryan, [#311](https://github.com/tempoxyz/mpp-go/pull/311))

### Patch Changes

- Restricted the challenge `header` auth-param to `Payment-Authorization`, as the spec requires: a received challenge with any other value (including `Authorization` or empty) now fails with `mpp.ErrUnsupportedCredentialHeader` and gets no credential, while clients still pay another challenge in the same response. `WithHeader` and `VerifyParams.Header` now reject names other than Authorization and Payment-Authorization. (by @brendanjryan, [#325](https://github.com/tempoxyz/mpp-go/pull/325))
- Changed the HTTP and MCP clients to resend the same Credential when a payment-required answer offers the Challenge just answered again (signing a new one only after an invalid-payload problem), and to pay any other Challenge with a new Credential, at most three times, as mppx does. Changed the MCP client to treat only -32042 errors, -32043 errors whose httpStatus is 402 or absent, and -32602 errors with an invalid-payload problem as payment-required, so other errors are the call's final answer. (by @brendanjryan, [#328](https://github.com/tempoxyz/mpp-go/pull/328))
- Fixed formatting a parsed receipt so an explicitly empty `externalId` or `subscriptionId` is kept instead of dropped, as in mppx. (by @brendanjryan, [#326](https://github.com/tempoxyz/mpp-go/pull/326))
- Zone clients resumed a pending withdrawal instead of withdrawing again and refused expired or cross-origin challenges, as mppx does. Servers granted `ZoneCredentialGrace` only to challenges carrying the `_mppx_expiry_grace` marker and rejected it with a Relay. (by @brendanjryan, [#327](https://github.com/tempoxyz/mpp-go/pull/327))

## `github.com/tempoxyz/mpp-go@0.9.1`

### Patch Changes

- Updated Go to 1.26.11. (by @brendanjryan, [#321](https://github.com/tempoxyz/mpp-go/pull/321))
- Prevented duplicate MCP payments and preserved access-key restrictions during sponsored transaction simulation. Updated Echo to v5.4.4 and corrected payment receipt handling. (by @brendanjryan, [#307](https://github.com/tempoxyz/mpp-go/pull/307))
- Added `pkg/tempo/sqlstore`, a replay-protection store on `database/sql` (Postgres or SQLite 3.35+) ported from mppx's `Store.sql()`, with single-statement atomic writes that never replace a live claim. `Store.PurgeExpired` deletes claims expired longer than `Options.PurgeGrace` (one hour by default). (by @brendanjryan, [#308](https://github.com/tempoxyz/mpp-go/pull/308))

## `github.com/tempoxyz/mpp-go@0.9.0`

### Minor Changes

- Moved the Echo adapter (`pkg/server/echo`) from Echo v4 to Echo v5: `Credential`, `Receipt` and the middleware handlers now take `*echo.Context`. Echo v4 has unpatched advisories (GO-2026-6872, GO-2026-6875) fixed only in v5. Also upgraded github.com/andybalholm/brotli to v1.2.7 for GO-2026-6888. (by @brendanjryan, [#310](https://github.com/tempoxyz/mpp-go/pull/310))
- `pkg/tempo` no longer imports go-ethereum's `signer/core/apitypes`: `ProofTypedDataHash` computes the EIP-712 digest of the fixed proof types inline, byte for byte as before, so `pkg/tempo` and the Tempo client and server no longer compile go-eth-kzg, gnark-crypto, c-kzg and their dependencies. `ProofTypedData` now returns the new `tempo.TypedData` (with `TypedDataDomain` and `TypedDataField`) instead of `apitypes.TypedData`; it keeps the same field names and JSON shape, so code reading `Domain`, `Types`, `PrimaryType` and `Message` compiles unchanged, but the return type changes, so this is a minor bump. (by @brendanjryan, [#305](https://github.com/tempoxyz/mpp-go/pull/305))
**API break: `tempo.RedisStore` and `tempo.NewRedisStore` moved to the new `github.com/tempoxyz/mpp-go/pkg/tempo/redisstore` package as `redisstore.Store` and `redisstore.New`.** Replace `tempo.NewRedisStore(client, ttl)` with `redisstore.New(client, ttl)`; the behavior is unchanged. Importing `pkg/tempo` (and the Tempo client and server packages) no longer links `github.com/redis/go-redis/v9`: only programs that use the Redis store do. (by @brendanjryan, [#303](https://github.com/tempoxyz/mpp-go/pull/303))
- `pkg/server` no longer imports `pkg/tempo`, so the core server, `pkg/mcp/jsonrpc` and the Gin, Echo and Fiber adapters no longer compile go-ethereum, gnark-crypto, go-eth-kzg, go-redis and tempo-go: `go list -deps ./pkg/server` now lists only `github.com/gowebpki/jcs` outside the standard library (13 modules before). `ChargeParams.Splits` and `ChargeParams.SupportedModes` use the new dependency-free `pkg/tempo/tempoparams` package, and `tempo.SplitParams`, `tempo.ChargeMode`, `tempo.ChargeModePull` and `tempo.ChargeModePush` are now aliases of its types and constants, so existing code compiles unchanged.
- The change is source-compatible, but apidiff reports the moved types as incompatible (their package path changes, which `%T` and reflection show), so this is a minor bump. (by @brendanjryan, [#302](https://github.com/tempoxyz/mpp-go/pull/302))

### Patch Changes

- Added `FeeToken` to the Tempo charge client's `Config`, as mppx's charge client `feeToken` option: unsponsored transactions pay their fee in that token instead of the charge currency, so an access key whose spending limits exclude the currency's fee can still pay. (by @brendanjryan, [#298](https://github.com/tempoxyz/mpp-go/pull/298))
- Fixed Tempo charge settlement failing after a paid transaction was accepted: a broadcast rejected with `ExpiringNonceReplay` (for example, a retried send) now waits for the transaction's receipt instead of failing. (by @brendanjryan, [#296](https://github.com/tempoxyz/mpp-go/pull/296))
- Added `PaymentSimulationError` to the Tempo charge server, as mppx's: a fee-sponsored transaction whose sender or sponsored preflight simulation the node rejects now carries one as the cause of the unchanged "transaction preflight failed" verification error, naming the failing phase, the sender, the fee payer (sponsored phase) and the payment token (single TIP-20 transfer or transferWithMemo call), with the node's error as its cause. Transport failures are not tagged. (by @brendanjryan, [#312](https://github.com/tempoxyz/mpp-go/pull/312))
- Removed the apidiff API compatibility workflow from CI. Breaking changes under pkg/ still need a minor changelog entry. (by @brendanjryan, [#313](https://github.com/tempoxyz/mpp-go/pull/313))
- Restored expiry protection when a retry reselected the caller's original Credential after sending another one. An expired caller Credential is returned for reconciliation instead of authorizing a replacement payment. (by @brendanjryan, [#295](https://github.com/tempoxyz/mpp-go/pull/295))
- Reuse caller-supplied payment credentials when recovering receipts for the same challenge instead of authorizing another payment. (by @brendanjryan, [#282](https://github.com/tempoxyz/mpp-go/pull/282))
- Refused to sign a sponsored Tempo charge transaction when slow preparation (gas or access-key RPCs) left the challenge or the transaction's `valid_before` with less than 15 seconds of validity: the client checks both again right before signing and reports the slow-preparation case with `ErrSponsoredPreparationTooSlow`. (by @brendanjryan, [#297](https://github.com/tempoxyz/mpp-go/pull/297))
- Fixed the Tempo charge server's final sponsored simulation billing the sender's fee token. Since Tempo v1.18 an `eth_call` checks the fee payer's fee token balance, and the node recovers the fee payer only from `feePayerSignature`, ignoring a bare `feePayer` address, so sponsored payments failed with "insufficient fee token balance" when the sponsor paid in a fee token the sender did not hold. The sender's simulation now runs at the transaction's gas limit with its nonce fields and no fee fields, so it bounds the broadcast's gas without charging the sender. The final simulation then carries the fee payer's signature: a hosted fee payer's as it signed it, and for a local fee payer a simulation-only signature over a copy with up to 6,000 more gas, because `eth_call` skips fee collection and leaves the fee token's storage slots cold, so a sponsored `eth_call` needs exactly 6,000 more gas than the mined transaction when its calls touch the fee token; that copy is checked against the fee payer policy before it is signed and is never broadcast. When the final simulation could not get the full 6,000 (always with a hosted fee payer), an out-of-gas error there alone no longer rejects the payment: only the node's own JSON-RPC error counts, when its message starts with "out of gas" or "intrinsic gas too low" and it is neither an execution revert nor carries revert data, so a revert or wrapper message that mentions gas still rejects it. The broadcast transaction's gas is unchanged. (by @brendanjryan, [#306](https://github.com/tempoxyz/mpp-go/pull/306))
- Updated tempo-go to v0.8.0, whose `client.WithHeaders` option lets `tempo.NewRPCClientWithOptions` send a Tempo API key in the `tempo-api-key` header to the hosted RPC (`https://api.tempo.xyz/rpc`), as mppx, pympp and mpp-rs allow. (by @brendanjryan, [#301](https://github.com/tempoxyz/mpp-go/pull/301))
- Clients no longer depend on `golang.org/x/net` and `golang.org/x/text`: before signing a zero-amount Tempo proof, the realm check compares the request hostname with the realm without IDNA conversion, as mppx compares the realm with the URL's ASCII hostname. ASCII hostnames and realms behave as before (equal ignoring case). A hostname or realm with a non-ASCII character no longer owns a realm, so a client refuses to sign a proof for a Unicode domain unless the request URL and the realm both use its `xn--` form (previously both sides were converted with IDNA); the refusal error then says to use the `xn--` form in the request URL. This is a behavior change for clients that request Unicode hostnames. `go list -deps ./pkg/client` now lists only `github.com/gowebpki/jcs` outside the standard library. (by @brendanjryan, [#304](https://github.com/tempoxyz/mpp-go/pull/304))

## `github.com/tempoxyz/mpp-go@0.8.0`

### Minor Changes

**Rolling upgrades: a fleet that mixes this release with replicas on 0.4.0 to 0.6.0 MUST create its servers with `server.WithChallengeNonce(false)` (or set `VerifyParams.DisableChallengeNonce`) until every replica runs this release.** Those released verifiers reject `_mppx_nonce` Challenges, possibly after a hash payment has settled. Drop the option once the upgrade is complete.
- Every issued Challenge is now unique by default, as in mppx: the server binds a random `_mppx_nonce` (32 bytes as 0x-prefixed hex, mppx's `ChallengeMeta.withNonce`) into its opaque metadata, so identical charges no longer share a Challenge ID. `VerifyParams.EnableChallengeNonce` is replaced by `VerifyParams.DisableChallengeNonce`. Verification accepts Challenges without a nonce and ones an earlier release issued with `_mpp_nonce`, and both keys stay reserved in `ChargeParams.Meta`. (by @brendanjryan, [#281](https://github.com/tempoxyz/mpp-go/pull/281))
**Wire break: verifiers on earlier mpp-go releases reject Challenges this release issues for scoped routes, and this release rejects theirs.** Roll every replica to this release together, or drain outstanding Challenges (5 minutes by default) first.
- The route scope now uses mppx's wire format. Instead of a `_mppx_scope` `{route, resource, query}` map inside the challenge request, the server binds a `"GET /route"` string (upper-case method, space, route template, or the request path without a template) into the HMAC-bound opaque metadata as `_mppx_scope`, byte-for-byte as mppx does, so Go and mppx servers sharing a secret accept each other's scoped Challenges. As in mppx, the resource and query are no longer bound: a Credential is accepted on any resource of the route it was issued for, and rejected on another route.
- API changes: `ChargeParams.MppxScope` is now a `string`, `ScopeFromHTTPRequest` returns a `string`, and `ChargeParams.WithDefaultScope` binds a request's scope only to params that set none (through `MppxScope` or `Meta["_mppx_scope"]`). Setting `MppxScope` and a different `Meta["_mppx_scope"]` is a server error, as in mppx. (by @brendanjryan, [#288](https://github.com/tempoxyz/mpp-go/pull/288))
- The HTTP client now fails a request whose first 402 offers no Challenge a configured method can pay (including one whose `OrderChallenges` hook returns none) with a `*client.NoMethodFoundError`, matching `client.ErrNoMethodFound` and carrying mppx's message (`No method found for challenges: tempo.charge. Available: ...`), instead of returning the 402. A 402 answering a paid retry is still returned, as in mppx. (by @brendanjryan, [#280](https://github.com/tempoxyz/mpp-go/pull/280))
- Aligned Tempo charge proofs and submission modes with mppx:
- The server now pays a zero-amount charge only with a proof credential, sponsored or not (it used to accept a transaction or hash credential for an unsponsored zero-amount charge), and accepts Keychain V1 (type 0x03) proof envelopes, whose inner signature signs the proof digest, alongside Keychain V2.
- A push (hash) credential now pays a sponsored challenge: the client broadcasts the transaction and pays its fees itself. The client no longer refuses `CredentialTypeHash` for sponsored challenges, and the server no longer requires a transaction credential for them.
- Without `Config.CredentialType`, the Tempo client pulls, and pushes when the challenge's `methodDetails.supportedModes` allows only push (mppx uses `supportedModes[0]`).
- Issuing a push-only sponsored charge no longer requires its challenge to expire at least 15 seconds after issuance, since it never uses the fee payer. (by @brendanjryan, [#280](https://github.com/tempoxyz/mpp-go/pull/280))
- Aligned Tempo fee sponsorship with mppx:
- The fee payer is configured on the server only. `Config.FeePayerURL` (and the new `IntentConfig.FeePayerURL`) now names a hosted fee-payer service, and the new `HostedFeePayer{URL, Headers, HTTPClient}` adds request headers such as authorization. The server enforces its sponsor policy and simulates the sender's calls, asks the service to co-sign with `eth_fillTransaction` in mppx's request shape, keeps only the returned `feePayerSignature` and `feeToken` (checked against `AllowedFeeTokens` when set), recovers the sponsor from the signature, simulates the final transaction with it and broadcasts it itself. Challenges no longer carry `methodDetails.feePayerUrl`, servers ignore it in old challenges (it still parses), `eth_signRawTransaction` is no longer used, and setting the deprecated `ChargeParams.FeePayerURL` is an error.
- A Tempo method with a fee payer (local signer or hosted) sponsors every route unless the route sets the new `ChargeParams.DisableFeePayer` (mppx's `feePayer: false`), and never advertises sponsorship without one: `Config.FeePayer` or `ChargeParams.FeePayer` without a fee payer is an error, except with a Relay. Challenges issued by an older server for the same route without `feePayer` no longer match after upgrading; drain them first.
- Local co-signing accepts every Tempo sender signature (secp256k1, P256, WebAuthn, Keychain V1 and V2 with any inner signature, and multisig) and transactions carrying a keyAuthorization, and refuses any transaction with a non-empty authorizationList.
- Pre-broadcast simulations (`eth_call`) now carry the transaction's keyAuthorization as viem formats it.
- A Go client configured with `Config.CredentialType = tempo.CredentialTypeHash` now pays sponsored (`feePayer`) challenges in push mode, paying its own fees, as mppx does. Servers released before this change reject such a credential after the transfer is on chain, so upgrade servers before clients. The Transport no longer pays again after a 402 to a hash credential: it returns that response.
- The hosted fee payer's default HTTP client does not follow redirects, so its headers never reach another endpoint. (by @brendanjryan, [#280](https://github.com/tempoxyz/mpp-go/pull/280))

### Patch Changes

- Fixed zero-amount proofs signed by an access key whose AccountKeychain entry has an expiry of 0 being accepted: as in mppx, an access key authorizes a proof only while it is not revoked and its expiry is in the future. (by @brendanjryan, [#280](https://github.com/tempoxyz/mpp-go/pull/280))
- Reorganized AGENTS.md into the shared MPP shape and added the workflow that keeps its shared section in sync with tempoxyz/mpp-tools. (by @brendanjryan, [#290](https://github.com/tempoxyz/mpp-go/pull/290))
- Accept the RFC 9530 byte-sequence form (`sha-256=:base64:`) in `VerifyBodyDigest`, alongside the existing bare form. `ComputeBodyDigest` still emits the bare form, as mppx does. (by @brendanjryan, [#285](https://github.com/tempoxyz/mpp-go/pull/285))
- Compare canonical IDNA hostnames before signing zero-amount Tempo proofs, rejecting distinct Unicode domains that case folding conflates. (by @brendanjryan, [#283](https://github.com/tempoxyz/mpp-go/pull/283))
- The Tempo client now runs a configured `PaymentPolicy` before signing a zero-amount proof too (with amount "0" and the chain verified with the RPC), as mppx's client policy does, so `AllowChainIDs` and currency or recipient allowlists also gate proofs. Without a policy, proofs are still signed. (by @brendanjryan, [#280](https://github.com/tempoxyz/mpp-go/pull/280))
- Added `chargeclient.Config.AccessKey`: the Tempo charge client can pay as a Tempo access key on behalf of a root account, as an mppx client with a viem access-key account does. Transactions carry Keychain V2 signatures and, until the AccountKeychain reports the key authorized, the root account's signed `KeyAuthorization`; zero-amount proofs are signed with a Keychain V2 envelope naming the root account. The root account pays and is the credential source. (by @brendanjryan, [#280](https://github.com/tempoxyz/mpp-go/pull/280))
- The Tempo charge server verifies zero-amount proofs signed with P256 and WebAuthn keys, bare or inside a Keychain envelope, as mppx does with ox's SignatureEnvelope, using tempo-go v0.7.0's signer.RecoverEnvelope. Verification matches Tempo's: low-s P256 signatures over the digest (or its SHA-256 for pre-hashed keys), and WebAuthn assertions with user presence, no attested or extension data, type webauthn.get and the digest as challenge. As for secp256k1 access keys, the key must be an active access key of the credential's source. Upgraded tempo-go to v0.7.0, which decodes Keychain V1 and P256 or WebAuthn Keychain inner signatures, so only multisig sender envelopes are still carried as raw bytes. (by @brendanjryan, [#280](https://github.com/tempoxyz/mpp-go/pull/280))
- Stop automatic replacement payments when a direct-RPC transaction has an unknown outcome. Receipt recovery remains available using the original credential. (by @brendanjryan, [#284](https://github.com/tempoxyz/mpp-go/pull/284))
- Tempo charge verification now matches mppx for two zero-amount proof cases. A legacy Keychain V1 proof envelope (`0x03 || account || inner`), whose inner signature signs the proof hash itself, is accepted from an active access key; previously only Keychain V2 envelopes were. A zero-amount challenge is paid only with a proof credential: a hash or transaction credential is now rejected even without fee sponsorship, as mppx's `Zero-amount challenges require a proof credential`. (by @brendanjryan, [#287](https://github.com/tempoxyz/mpp-go/pull/287))

## `github.com/tempoxyz/mpp-go@0.7.0`

### Minor Changes

- Bind zero-amount Tempo proofs on MCP to the session that received the challenge: the client signs or reuses one only when the session's Streamable HTTP endpoint origin is trusted for the realm (by default an HTTPS endpoint whose hostname is the realm) and its HTTP client refuses cross-origin redirects (connect with the new mcpclient.Connect, or pass the new mcpclient.HTTPClient as the transport's HTTPClient), so a server can no longer relay another server's challenge through a shared client. Sessions without an endpoint (stdio, in-memory) need the optional Config.ValidateTempoProofSession, and sessions whose client follows cross-origin redirects are refused; origin-less Config.TrustedProofRealms entries no longer cover Streamable HTTP sessions. A cached Credential is reused only for an identical re-offered challenge. (by @brendanjryan, [#272](https://github.com/tempoxyz/mpp-go/pull/272))

### Patch Changes

- Updated the release workflow to tempoxyz/changelogs v0.11.0. (by @brendanjryan, [#265](https://github.com/tempoxyz/mpp-go/pull/265))
- Fixed a sponsored charge retry being rejected as `sponsored transaction already used` when the final replay claim failed after the transaction was included; the retry now recovers its receipt. (by @brendanjryan, [#276](https://github.com/tempoxyz/mpp-go/pull/276))
- Fixed a sponsored charge retry that arrives after its fee payer deadline being rejected for lack of remaining validity although its transaction was already included; with a local fee payer, the retry now recovers its receipt. (by @brendanjryan, [#278](https://github.com/tempoxyz/mpp-go/pull/278))
- Return ambiguous relay settlement as a terminal payment-outcome-unknown response without retry offers, including unusable successful receipts. Preserve settlement_unknown metadata for application reconciliation. (by @brendanjryan, [#273](https://github.com/tempoxyz/mpp-go/pull/273))
- Updated echo to v4.16.1, chi to v5.4.0 and compress to v1.18.7. (by @grandizzy, [#275](https://github.com/tempoxyz/mpp-go/pull/275))

## `github.com/tempoxyz/mpp-go@0.6.0`

### Minor Changes

- Remove the deprecated APIs that the canonical core, client, Tempo and server APIs replaced. Wire behavior is unchanged. Migrate as follows:
- | Package | Removed | Use instead |
- | --- | --- | --- |
- | `mpp` | `FromAuthenticate` | `ParseChallenge` |
- | `mpp` | `FormatAuthenticate`, `FormatAuthenticateStrict` | `FormatChallenge`, which writes `c.Realm` and returns an error |
- | `mpp` | `(*Challenge).Verify(secret, realm)` | `(*Challenge).VerifyID(secret)` plus a `c.Realm == realm` check |
- | `mpp` | `FromAuthorization` | `ParseCredential` |
- | `mpp` | `FormatAuthorization` | `FormatCredential` |
- | `mpp` | `FromPaymentReceipt` | `ParseReceipt` |
- | `mpp` | `FormatReceipt`, `FormatPaymentReceipt`, `(*Receipt).ToPaymentReceipt` | `FormatReceiptWithError` |
- | `mpp` | `WithExtra` | `WithExtensions` (top-level receipt fields, as mppx and mpp-rs emit) |
- | `mpp` | `Expires.Seconds/Minutes/Hours/Days/Weeks(n)` | `ExpiresIn(n * time.Minute)` and so on |
- | `mpp` | `BodyDigest.Compute`, `BodyDigest.Verify` | `ComputeBodyDigest`, `VerifyBodyDigest` with the raw body bytes |
- | `mpp` | `ParseUnits` | `ParseAmount` (`*big.Int`, no int64 overflow) |
- | `mpp` | `TransformUnits` | convert amounts with `ParseAmount` when building the request |
- | `client` | `NewTransport`, `TransportOption` | `NewHTTPTransport(methods, inner, opts...)` (returns configuration errors) or `NewHTTPClient` |
- | `client` | `WithTransportOnChallenge` | `WithOnChallenge` |
- | `client` | `WithTransportPaymentPreferences` | `WithPaymentPreferences` |
- | `client` | `WithTransportTrustedProofRealm`, `WithTrustedTempoProofRealm` | the Tempo charge client's `Config.TrustedProofRealms` |
- | `mcp/client` | `Config.TrustedTempoProofRealms` | a `TrustedProofRealm` without an `Origin` in the Tempo charge client's `Config.TrustedProofRealms`; its `Realm` must match the challenge realm exactly, including case (the removed field compared case-insensitively) |
- | `server` | `WriteChallenge`, `WriteChallenges` | `WritePaymentResponse(w, nil, challenges...)` |
- | `server` | `WritePaymentErrorWithChallenge`, `WritePaymentErrorWithChallenges` | `WritePaymentResponse(w, err, challenges...)` |
- | `server` | `WritePaymentError` | `WritePaymentResponse(w, err)` |
- | `server` | `ComposeCharge` | `Compose` (same arguments) |
- | `server/fiber` | `WriteChallenge`, `WriteChallenges`, `WritePaymentErrorWithChallenge`, `WritePaymentErrorWithChallenges`, `WritePaymentError` | `WritePaymentResponse(c, err, challenges...)` |
- | `tempo` | `DefaultRPCURLForChain` | `RPCURLForChain`, which reports unknown chain IDs |
- | `tempo` | `MainnetUSDCAddress` | `USDCEAddress` |
- | `tempo` | `FeePayerWindow` | `SponsoredValidBeforeWindow` |
- | `tempo/server` | `NewMethod`, `MethodConfig` | `New(Config{...})`; share one verifier with `Config.Intent` |
- | `tempo/server` | `Config.FeePayerPolicies`, `IntentConfig.FeePayerPolicies` | `AllowedFeeTokens` (in the order to try) and `FeePayerPolicy` |
- | `tempo/server` | `Config.FeePayerPrivateKeyEnv`, `IntentConfig.FeePayerPrivateKeyEnv` | `FeePayerPrivateKey: os.Getenv("NAME")` |
- The realm written by the removed realm-taking writers is now always the Challenge's own `Realm`, which its ID binds. Without the removed realm pins, a zero-amount `tempo/charge` proof is paid only when the Tempo method's `OriginValidator` (its `Config.TrustedProofRealms`) accepts it, or, for methods without one, when the request origin owns the realm.
- The deprecated APIs this release still kept are removed as well; see `remove-remaining-deprecated-apis.md`. (by @BrendanRyan, [#267](https://github.com/tempoxyz/mpp-go/pull/267))
- Remove the last deprecated APIs, which were kept for the mpp-tools conformance adapter and the READMEs. Migrate as follows:
- | Package | Removed | Use instead |
- | --- | --- | --- |
- | `mpp` | `NewChallenge` | `NewChallengeWithError`, which returns the error `NewChallenge` panicked with |
- | `mpp` | `GenerateChallengeID` | `GenerateChallengeIDWithError` |
- | `mpp` | `(*Challenge).ToAuthenticate(realm)`, `(*Challenge).ToAuthenticateStrict(realm)` | `FormatChallenge(c)`, which writes `c.Realm` and returns an error |
- | `mpp` | `(*Credential).ToAuthorization()`, `FormatAuthorizationStrict` | `FormatCredential(c)` |
- | `mpp` | `ParsePaymentReceipt` | `ParseReceipt` |
- | `mpp` | `Receipt.Extra` | `Receipt.Extensions["extra"]` (set it with `WithExtensions`) |
- | `server` | `ChargeParams.EnableChallengeNonce` | `server.New(..., server.WithChallengeNonce(true))`; `VerifyParams.EnableChallengeNonce` is unchanged |
- | `tempo` | `ChargeSponsoredChallengeStoreKey` | `ChargeSponsoredTransactionStoreKey` (verification still rejects Challenges reserved under the legacy key) |
- | `tempo/server` | `MethodFromConfig` | `New` (same `Config`) |
- | `tempo/server` | `Config.Currency` | `Config.Currencies: []string{currency}` |
- A top-level `"extra"` receipt field is now an ordinary method-defined extension: `ParseReceipt` keeps it in `Receipt.Extensions["extra"]` (any JSON value, not only an object) and `FormatReceiptWithError` writes it back at the top level, so the wire is unchanged. An empty `"extra"` object is still dropped.
- `Config.Currencies: []string{currency}` requires a 0x-prefixed address; the removed `Currency` field accepted any string verbatim. (by @BrendanRyan, [#267](https://github.com/tempoxyz/mpp-go/pull/267))

### Patch Changes

- Canonicalize Tempo split amounts in `tempo.ParseChargeRequest`, as the total amount already is. A split amount with leading zeros or surrounding whitespace (such as `"0100"` or `" 50 "`) was kept as written, so the server rejected a matching transfer because it compares split amounts as decimal strings, and the client failed to build the transfer for a whitespace-padded amount. (by @BrendanRyan, [#261](https://github.com/tempoxyz/mpp-go/pull/261))
- The examples' `devnet.WaitForRPC` now waits until the local devnet builds blocks at the current time, not only until it answers `eth_chainId`, so funding a freshly started devnet no longer fails with `valid_before ... too far in the future`.
- Start the devnet with `docker compose up -d --wait`: it returns once the localnet image's health check reports its setup complete. (by @BrendanRyan, [#269](https://github.com/tempoxyz/mpp-go/pull/269))
- Unified the server charge flow and added server APIs.
- One framework-neutral flow now runs `ChargeMiddleware`, `ComposeMiddleware` and the Gin, Echo and Fiber adapters; `ChargeMiddleware` behaves as `ComposeMiddleware` with one offer.
- Added `server.Compose` (replaces the deprecated `ComposeCharge`), the `server.Offer` alias of `ComposeConfig`, `(*Mpp).ChargeRequest` and `server.ComposeRequest`, which read the credential, body and route scope from an `*http.Request`, and `(*ChargeResult).ServeHTTP`, which writes the 402 or problem response. Added `(*VerifyResult).IsChallenge`.
- Added `ComposeMiddleware` to the Gin, Echo and Fiber adapters.
- Added `server.WithChallengeNonce`; `ChargeParams.EnableChallengeNonce` is deprecated and still enables the nonce for its call.
- Added `server.WithEvents` with `ChallengeCreated`, `PaymentSucceeded` and `PaymentFailed` hooks, like mppx's `onChallengeCreated`, `onPaymentSuccess` and `onPaymentFailed`. `ChallengeCreated` fires only for Challenges a response returns, after the whole set is issued, and a panic in any hook is recovered so it cannot abort a request.
- Call `res.ServeHTTP(w, r)` on every `ChargeRequest` or `ComposeRequest` result before writing the resource: for a verified payment it sets `Payment-Receipt` and `Cache-Control: private`.
- `server.New` now defaults an empty secret key to `MPP_SECRET_KEY` and rejects a typed nil `Method`. An empty realm stays empty; pass `server.DetectRealm()` for the environment's realm.
- Behavior changes: the initial `402` from `ComposeMiddleware` and the Fiber `ChargeMiddleware` no longer carries a problem body, like `ChargeMiddleware` (`fiberadapter.WritePaymentResponse` still writes one). `ChargeMiddleware` and the adapters answer a Credential for a payment method the route does not offer with `400` method-unsupported, like `ComposeMiddleware`, instead of a `402` invalid-challenge with a retry offer; a Credential for an offered method with an intent or request no offer matches still gets the `402` with retry offers. In a composition mixing handlers with and without `WithRequiresAuth`, each offer accepts a Credential only from the header it reads (`Payment-Authorization` or `Authorization`); one sent in the other header gets a `402` invalid-challenge. (by @BrendanRyan, [#263](https://github.com/tempoxyz/mpp-go/pull/263))
- Simplify the Tempo and client APIs, additively.
- `tempo`: `ChainIDMainnet` and `ChainIDModerato`, `USDCEAddress` (`MainnetUSDCAddress` is deprecated) and `NewRPCClientWithOptions`. `DefaultRPCURLForChain`, which maps unknown chains to mainnet, is deprecated in favor of `RPCURLForChain`.
- `tempo/server`: `New(Config)` is the one constructor; `MethodFromConfig` and `NewMethod` are deprecated. `AllowedFeeTokens` and a single `FeePayerPolicy` (as in mppx) replace the deprecated `FeePayerPolicies` map (a `FeePayerPolicy` that sets only `MaxFeePerGas` below the 100 gwei default lowers the default priority fee to it), and `FeePayerPrivateKeyEnv` is deprecated. A `FeeToken` missing from an explicit `AllowedFeeTokens` list is now rejected at construction instead of failing every sponsored request. Setting both `Config.Intent` and `Relay` is now an error rather than silently dropping the Intent. RPC clients built from URLs are reused instead of rebuilt per credential.
- `tempo/client`: a `PaymentPolicy` type with `MaxAmount`, `MaxAtomicAmount`, `AllowChainIDs` and `AllPolicies`; `Config.TrustedProofRealms`; the method implements `client.OriginValidator`. The RPC client is built once.
- `client`: `NewHTTPClient` returns a standard `*http.Client` with same-origin redirects, and `NewHTTPTransport` reports configuration errors at construction; both take `Option`. New `WithMaxRetries`, `WithOrderChallenges`, `OrderChallenges`, `OriginValidator` and `ErrPaymentDeclined`, which an `OnChallenge` decline now matches (only when the hook returns an error before a credential is created). `NewTransport`, `TransportOption`, the `WithTransport*` options and `WithTrustedTempoProofRealm` are deprecated; a realm it pins only overrides a method's `OriginValidator` for zero-amount `tempo/charge` proofs. Origin checks (same-origin redirects, payment origins and pinned realms) now treat a default port as absent, so `https://h` and `https://h:443` are the same origin.
- `mcp/client`: `Middleware(Config)` installs payment handling without `Wrap`'s registry; `ErrPaymentDeclined` is `client.ErrPaymentDeclined`; `TrustedTempoProofRealms` is deprecated in favor of the Tempo method's `TrustedProofRealms`, and only overrides a method's `OriginValidator` for zero-amount `tempo/charge` proofs. (by @BrendanRyan, [#264](https://github.com/tempoxyz/mpp-go/pull/264))

## `github.com/tempoxyz/mpp-go@0.5.1`

### Patch Changes

- Core API cleanup: one canonical way per operation, with the old spellings kept
- as deprecated wrappers.
- `mpp.FormatChallenge(c) (string, error)` writes `c.Realm`, the realm the
-   challenge ID binds, and returns formatting errors.
-   It rejects a method `ParseChallenge` would reject.
-   `(*Challenge).VerifyID(secret)` checks an ID against `c.Realm`; callers
-   still compare `c.Realm` with the realm they expect.
- `mpp.FormatCredential(c) (string, error)` and
-   `mpp.FormatReceiptWithError(r) (string, error)` return formatting errors and
-   reject what `ParseCredential` and `ParseReceipt` would reject: a credential
-   missing challenge id, method, intent or request, or with a nil payload; a
-   receipt with an empty method, a status other than `"success"`, or a header
-   over the size limit. The HTTP and MCP clients report such a credential as a
-   local error without sending it.
-   `mpp.WithExtensions` sets top-level receipt extension fields.
- `mpp.ChallengesFromResponse` and `mpp.ReceiptFromResponse` parse a
-   `*http.Response`, handling repeated and merged `WWW-Authenticate` fields and
-   ignoring other schemes.
- `mpp.ExpiresIn`, `mpp.ParseExpires` and `mpp.CheckExpires` replace the
-   `mpp.Expires` helpers and the SDK's duplicated expiry parsers.
-   `mpp.ComputeBodyDigest` and `mpp.VerifyBodyDigest` take raw bytes and never
-   panic. `mpp.ParseAmount` returns a `*big.Int`, so 18-decimal amounts do not
-   overflow.
- `mpp.IntentCharge` and `mpp.IntentSession` constants; `tempo.IntentCharge`
-   refers to `mpp.IntentCharge`.
- `mpp.ErrorType` implements `error` and `*mpp.PaymentError` implements `Is`, so
-   `errors.Is(err, mpp.ErrorTypeMalformedCredential)` works through wrapping.
- `server.WritePaymentResponse(w, err, challenges...)` and
-   `fiberadapter.WritePaymentResponse(c, err, challenges...)` write initial
-   402s, problem details and retry challenges, with each challenge's own realm.
-   Server body digests now return an error instead of panicking for an
-   unsupported `Body` such as an `io.Reader`. After a payment settles, the
-   middlewares always serve the handler: a receipt that cannot be formatted is
-   left out of `Payment-Receipt` rather than failing the request.
- Composed charges match a credential against the header as received, so a
-   valid credential whose re-encoding would exceed the size limit no longer
-   fails with a 500.
- Deprecated: `FormatAuthenticate`, `FormatAuthenticateStrict`,
- `(*Challenge).ToAuthenticate`, `ToAuthenticateStrict`, `Verify`,
- `FromAuthenticate`, `NewChallenge`, `GenerateChallengeID`,
- `FormatAuthorization`, `FormatAuthorizationStrict`,
- `(*Credential).ToAuthorization`, `FromAuthorization`, `ParsePaymentReceipt`,
- `FormatPaymentReceipt`, `FromPaymentReceipt`, `FormatReceipt`,
- `(*Receipt).ToPaymentReceipt`, `Receipt.Extra`, `WithExtra`, `Expires`,
- `BodyDigest`, `ParseUnits`, `TransformUnits`, and in `server` and
- `fiberadapter` `WritePaymentError`, `WritePaymentErrorWithChallenge`,
- `WritePaymentErrorWithChallenges`, `WriteChallenge` and `WriteChallenges`. (by @BrendanRyan, [#260](https://github.com/tempoxyz/mpp-go/pull/260))
- Made the live integration tests self-contained: they moved to the nested module `tests/`, which starts the pinned Tempo localnet from `docker-compose.yml` with testcontainers when `TEMPO_RPC_URL` is unset. Added live tests for each framework adapter, a paid MCP tool call, `tempo.RedisStore` replay protection against a real Redis, and the examples' smoke tests, plus a cross-SDK smoke workflow against mppx. The examples' devnet helpers now stop when their context ends and wrap the last RPC error. (by @BrendanRyan, [#256](https://github.com/tempoxyz/mpp-go/pull/256))
- Pinned the changelog release workflow to tempoxyz/changelogs v0.10.0. (by @BrendanRyan, [#252](https://github.com/tempoxyz/mpp-go/pull/252))
- Fix server and client edge cases. `ChargeMiddleware`, `ComposeMiddleware` and the Gin, Echo and Fiber adapters keep a caller-set `ChargeParams.MppxScope` instead of overwriting it, and no longer write a response header after a handler hijacks the connection. Server misconfiguration (reserved `_mpp_nonce` metadata, a challenge request or description that cannot be encoded, no offers) now returns a 500 internal payment error instead of a client 400, whether or not the request carries a credential (`WritePaymentErrorWithChallenges` and its Fiber equivalent included); a request whose path or query alone makes the challenge header too large gets a 414 URI Too Long, classified by the new `server.ChallengeSerializationError`. An `mpp.ErrPaymentOutcomeUnknown` problem is sent without retry challenges (`server.IsPaymentOutcomeUnknown`), and `Transport` returns a 402 `payment-outcome-unknown` response to the caller instead of paying again. `ParseReceipt` also keeps `fundingCurrency` in `Receipt.Extensions` (the named field wins when formatting), so it round-trips through code that copies only extensions, as the mpp-tools conformance vector `success_receipt_extension_fields` expects. Also, a credential missing the required body digest gets an `invalid-challenge` problem with its fresh challenge. `server.New` rejects a nil method. `client.Client` keeps net/http's 10-redirect limit when its `http.Client` has no `CheckRedirect`, and runs a custom `CheckRedirect` before its own check, which still refuses every cross-origin redirect. `Transport` closes the request body on early errors without closing it twice, and returns `PaymentOutcomeUnknownError` when a request carrying a credential, including one the caller set, fails without a response; `client.Client` keeps that error when its `http.Client.Timeout` expires. A malformed credential that coincides with a failure to issue challenges in `ComposeCharge` and `ComposeMiddleware` now reports the internal error instead of a malformed-credential 402. Adds `mpp.ErrPaymentActionRequired` and `mpp.ErrPaymentOutcomeUnknown`, matching mppx. Relay calls without a configured `HTTPClient` time out after 30 seconds. (by @BrendanRyan, [#253](https://github.com/tempoxyz/mpp-go/pull/253))
- Tempo charge settlement no longer locks out a paid credential. When the receipt wait fails after a successful broadcast, the verifier releases its replay claims and returns a verification error saying the outcome is unknown; a retry with the same credential first looks up the receipt of the transaction it would broadcast and, when that transaction is already included, settles from its receipt without simulating it again (its spent balance and nonce would fail the simulation); otherwise it re-broadcasts the signed transaction, which the node includes at most once, as in mppx. A local fee payer re-signs a sponsored retry identically, so sponsored retries recover the same way; without a configured `FeeToken`, whose fee token is picked by live balance, the retry also looks up the transaction it would have signed with every other allowed fee token, so a changed fee-payer balance does not hide an included payment; with a local fee payer, the sponsored sender is now simulated after its replay claim and co-signature. The receipt wait now outlives a client disconnect within its existing budget, sponsored charges release their claim the same way, and claims are kept only for a transaction that was included (reverted, or not satisfying the charge), including a reverted transaction found after `eth_sendRawTransaction` fails, which now returns `transaction reverted` instead of `transaction submission failed`. When the node rejects the broadcast as a duplicate of a transaction it already holds (`already known`), as on a retry while the first attempt is still pending, the verifier waits for its receipt for the full receipt budget and, if it is still unresolved, returns the outcome-unknown error instead of `transaction submission failed`. The verifier rejects a broadcast hash that differs from the signed transaction's hash, and a failure to release a claim after a failed broadcast is now reported instead of ignored.
- Add the optional `tempo.ExpiringStore` interface (`PutIfAbsentUntil`), implemented by `MemoryStore` and `RedisStore` (with `SET NX EXAT`, an absolute deadline that verifier clock skew cannot shorten; Redis 6.2 or later), and the opt-in `ExpireReplayKeys` setting on the charge server's `Config` and `IntentConfig`. With it, the verifier lets replay keys expire ten minutes after the challenge's expiry, the moment after which the credential can no longer be accepted; it requires a store that implements `tempo.ExpiringStore`, and is only safe when credentials reach the verifier through `server.Mpp`, which verifies the challenge HMAC including its expiry. By default replay keys are still kept forever with `PutIfAbsent`. `RedisStore.Get` matches `redis.Nil` with `errors.Is`. (by @BrendanRyan, [#257](https://github.com/tempoxyz/mpp-go/pull/257))
- Raised golang.org/x/net to v0.60.0, golang.org/x/text to v0.42.0 and github.com/quic-go/quic-go to v0.59.1 to fix reachable vulnerabilities reported by govulncheck. Added golangci-lint, govulncheck, API compatibility and nightly fuzzing checks. (by @BrendanRyan, [#258](https://github.com/tempoxyz/mpp-go/pull/258))
- Release automatically every Monday by enabling auto-merge on the changelog release PR from a scheduled workflow run. (by @BrendanRyan, [#245](https://github.com/tempoxyz/mpp-go/pull/245))

## `github.com/tempoxyz/mpp-go@0.5.0`

### Minor Changes

- Add MPP over MCP for the official MCP Go SDK (`github.com/modelcontextprotocol/go-sdk`), matching mppx's `mppx/mcp` client and server. `pkg/mcp/server` charges tool calls with `Charge` and `Compose`, reading the Credential from `_meta["org.paymentauth/credential"]`, returning payment errors with codes -32042, -32043, -32602 and -32603, and attaching receipts as `_meta["org.paymentauth/receipt"]`. `pkg/mcp/client` `Wrap` pays challenges from payment errors or `_meta["org.paymentauth/payment-required"]` results and retries the call, with approval and ordering hooks, reusing a Credential per Challenge and signing zero-amount Tempo proofs only for realms in `Config.TrustedTempoProofRealms`; `Receipt` reads the receipt. `pkg/mcp/jsonrpc` does the same for servers handling raw MCP JSON-RPC messages, matching mppx's `Transport.mcp()`. Adds `server.ComposeCharge` for non-HTTP transports, `client.SelectChallengeCandidates`, and the MCP constants, `MCPPaymentRequiredData` and `MCPReceipt` in `pkg/mpp`. (by @BrendanRyan, [#244](https://github.com/tempoxyz/mpp-go/pull/244))

## `github.com/tempoxyz/mpp-go@0.4.0`

### Minor Changes

- Require client payment methods to declare their supported intent and match challenges by method and intent. (by @BrendanRyan, [#138](https://github.com/tempoxyz/mpp-go/pull/138))
- Added an `OnChallenge` hook to the client, matching mppx's `onChallenge`: set it with `client.WithOnChallenge` or `client.WithTransportOnChallenge`. It runs after a 402 challenge is selected and before a credential is created. Return `(nil, nil)` to let the client pay as usual, return a credential (for example from the supplied `createCredential`, which takes a per-request context) to send it, or return an error to decline: the request then fails with that error and nothing is paid. (by @BrendanRyan, [#243](https://github.com/tempoxyz/mpp-go/pull/243))
- Advertise and rank client payment capabilities with `Accept-Payment`, and support multiple challenge-aware handlers for the same method and intent. (by @BrendanRyan, [#139](https://github.com/tempoxyz/mpp-go/pull/139))
- Offer ordered Tempo charge currencies from the server. By default the Tempo server method now issues one charge Challenge per accepted currency: OUSD then USDC.e on mainnet, and OUSD then pathUSD on Moderato. Unknown chains keep their previous single default. Added `MethodConfig.Currencies` and `Config.Currencies` for an ordered list that replaces the defaults, and deprecated the singular `Currency`, which still restricts acceptance to that one token. Setting both fields, passing an empty list, or passing an invalid address is rejected. Added `tempo.OUSDAddress`, `tempo.PathUSDAddress`, and `tempo.DefaultCurrenciesForChain`; `tempo.DefaultCurrencyForChain` and the default fee-payer policy values are unchanged.
- Added `server.ChargeOffersBuilder`, `ChargeResult.Challenges`, `server.WriteChallenges`, and `server.WritePaymentErrorWithChallenges` (plus Fiber equivalents). `Mpp.Charge`, `ChargeMiddleware`, `ComposeMiddleware`, and the Echo, Gin, and Fiber adapters advertise every offer in order and verify a Credential against the offer it echoes. A per-request `ChargeParams.Currency` still issues a single offer.
- Decoupled the local fee payer's fee token from the charge currency, matching mppx. A local fee payer now pays gas in the new `IntentConfig.FeeToken` / `Config.FeeToken` when set, otherwise in the first allowed fee token it holds a balance of (falling back to the first allowed token), and applies that token's fee-payer policy. Allowed fee tokens are the configured `FeePayerPolicies` tokens, or by default pathUSD plus USDC.e on mainnet and pathUSD on Moderato, so sponsored OUSD charges pay gas in pathUSD or USDC.e. Client-supplied fee tokens must be allowed. A local fee payer on Moderato therefore no longer pays gas in AlphaUSD by default; list it in `FeePayerPolicies` to keep it. Remote fee payers (`FeePayerURL`) select an allowed gas token independently of the charge currency; the returned token and its fee policy are validated before broadcast. Default unconfigured servers to mainnet offers and require a local signer for an explicit `FeeToken`. (by @DerekCofausper, [#178](https://github.com/tempoxyz/mpp-go/pull/178))
- Require an explicit payment policy before signing or broadcasting nonzero client payments. Provide the verified chain ID to the policy and document bounded payment approval. (by @BrendanRyan, [#191](https://github.com/tempoxyz/mpp-go/pull/191))
- Preserve method-defined top-level extension fields (such as `originTxHash`) when parsing and formatting payment receipts. draft-ietf-httpauth-payment §5.3 allows payment methods to define additional receipt fields, and the canonical mppx schema keeps them across a parse/format round trip; previously any top-level field outside the base set was silently dropped. Such fields are now retained on the new `Receipt.Extensions` map and re-emitted at the top level. (by @Erhnysr, [#115](https://github.com/tempoxyz/mpp-go/pull/115))
- Report the currency that funded a Tempo charge in its receipt. Added `Receipt.FundingCurrency` (the `fundingCurrency` receipt field) and `mpp.WithFundingCurrency`. The Tempo server sets it to the charge currency on transaction-credential receipts, and on hash-credential receipts when the transaction was sent by the credential's payer and contains only the expected transfers; otherwise it is left unset without failing the payment. (by @BrendanRyan, [#220](https://github.com/tempoxyz/mpp-go/pull/220))
- Reject server secret keys shorter than 32 bytes at construction instead of accepting forgeable HMAC-bound challenge IDs. `server.New` now returns `(*Mpp, error)`. (by @Erhnysr, [#112](https://github.com/tempoxyz/mpp-go/pull/112))
- Remove custom primary Tempo charge memos from server configuration and request parameters. Clients always generate attribution memos bound to the challenge and realm, and servers require that binding for both calldata and receipt validation. Split-specific memos remain supported. (by @DerekCofausper, [#162](https://github.com/tempoxyz/mpp-go/pull/162))
- Require explicit replay storage when constructing local payment verifiers. Reject missing and typed-nil stores before issuing payable challenges; replicated servers must share persistent replay keys. (by @BrendanRyan, [#190](https://github.com/tempoxyz/mpp-go/pull/190))
- Require the payment method when constructing successful receipts so they always contain this required base field. (by @BrendanRyan, [#150](https://github.com/tempoxyz/mpp-go/pull/150))
- Add split credential validation and broadcast lifecycle hooks, with Tempo API relay configuration for server-side charges. (by @BrendanRyan, [#110](https://github.com/tempoxyz/mpp-go/pull/110))

### Patch Changes

- Retry supported payment challenges up to three times and emit initial payment challenges without an error body. (by @BrendanRyan, [#140](https://github.com/tempoxyz/mpp-go/pull/140))
- Update the changelog release action to use Tempo's approved vendored pull request action. (by @DerekCofausper, [#206](https://github.com/tempoxyz/mpp-go/pull/206))
- Parsed `WWW-Authenticate` auth-param names case-insensitively. Challenges such as `ID="…", Realm="…"` no longer fail with missing required fields, and `id` plus `ID` is now rejected as a duplicate. (by @BrendanRyan, [#233](https://github.com/tempoxyz/mpp-go/pull/233))
- Decode challenge and credential JSON with `json.Number` so integers above 2^53 keep their digits. Re-encoding a request through `float64` changed the bytes the challenge ID is an HMAC over, making challenges the server itself issued fail verification. (by @monem, [#141](https://github.com/tempoxyz/mpp-go/pull/141))
- Reject automatic zero-amount Tempo proof challenges when the realm differs from the HTTP server hostname. (by @DerekCofausper, [#211](https://github.com/tempoxyz/mpp-go/pull/211))
- Tempo charge transaction credentials now bind a claimed `source` to the chain the challenge resolves to (the RPC's chain when the challenge has no `chainId`), in addition to the transaction sender. (by @BrendanRyan, [#221](https://github.com/tempoxyz/mpp-go/pull/221))
- `mpp.BodyDigest` no longer panics on JSON-compatible bodies such as slices, typed structs or `json.RawMessage`. A `json.RawMessage` or a value of a named string or byte-slice type is digested as is, and other values as their `json.Marshal` output. An `io.Reader` such as `http.Request.Body` still panics, since its JSON form would bind every request to the same digest. (by @BrendanRyan, [#230](https://github.com/tempoxyz/mpp-go/pull/230))
- Limit payment middleware request bodies to 4 MiB and return HTTP 413 for larger fixed-length or chunked bodies. Fiber applications should configure their transport BodyLimit at or below this bound because Fiber buffers before middleware. Configure HTTP read timeouts as well.
- Fiber payment middleware rejects encoded bodies with HTTP 415 before decompression. Oversized bodies use a generic HTTP 413 problem response. (by @BrendanRyan, [#194](https://github.com/tempoxyz/mpp-go/pull/194))
- Rejected authorization headers exceeding 16 KiB before extracting credentials. (by @BrendanRyan, [#197](https://github.com/tempoxyz/mpp-go/pull/197))
- Buffered GitHub Actions updates to satisfy the scanner's seven-day minimum age. (by @DerekCofausper, [44a724a](https://github.com/tempoxyz/mpp-go/commit/44a724a))
- Update Go to 1.26.10. (by @DerekCofausper, [#205](https://github.com/tempoxyz/mpp-go/pull/205))
- Broadcast Tempo charge transactions with secp256k1 sender signatures, including the inner secp256k1 signature of keychain (access key) envelopes, in the node's canonical encoding (recovery ID 27/28 instead of 0/1), so the reserved replay key matches the transaction hash the node derives and reports as the receipt reference. Matches `src/tempo/server/Charge.ts` in the canonical mppx implementation (wevm/mppx#818). (by @BrendanRyan, [#215](https://github.com/tempoxyz/mpp-go/pull/215))
- Canonicalize the transaction hash in `hash` credentials before looking up the receipt and reserving the replay-protection key, and reject values that are not 32-byte hex. Nodes resolve `0x`-prefixed, unprefixed and mixed-case spellings to the same transaction, so a paid hash could previously be redeemed once per spelling. (by @BrendanRyan, [#238](https://github.com/tempoxyz/mpp-go/pull/238))
- Use canonical problem URIs for invalid-payload and bad-request, and return 402 with a retry challenge for invalid credential payloads. Preserve wrapped payment error statuses and problem details during verification and HTTP response serialization, including Fiber.
- Regenerate rejected client credentials on invalid-payload responses even when a fixed expiry keeps the challenge ID unchanged. (by @BrendanRyan, [#177](https://github.com/tempoxyz/mpp-go/pull/177))
- Keep `methodDetails.chainId` when parsing charge requests decoded from the wire. Challenge JSON is decoded with `json.Number`, which `ParseChargeRequest` did not recognize, so every parsed challenge lost its chain ID and the client chain pin and server chain checks were skipped. `TransformUnits` now accepts `json.Number` decimals as well. (by @BrendanRyan, [#237](https://github.com/tempoxyz/mpp-go/pull/237))
- Rejected credentials presented at the exact instant their challenge expires, matching the Tempo charge verifier and mppx. (by @BrendanRyan, [#226](https://github.com/tempoxyz/mpp-go/pull/226))
- Build all example packages in CI and via `make build_examples` so framework and relay examples cannot compile-drift unnoticed. (by @Crazy, [#145](https://github.com/tempoxyz/mpp-go/pull/145))
- Fix the client challenge filter so a challenge whose `expires` cannot be parsed is skipped instead of treated as valid, preventing the client from paying a challenge the server is guaranteed to reject. (by @WinterRong, [#88](https://github.com/tempoxyz/mpp-go/pull/88))
- Check that a request can be sent again before creating a payment credential for it. A request whose body cannot be replayed (no `GetBody`, or `GetBody` failing) now returns an error without calling the payment method, instead of creating a credential the retry could never deliver. (by @Erhnysr, [#188](https://github.com/tempoxyz/mpp-go/pull/188))
- Return fresh WWW-Authenticate challenges from ComposeMiddleware when a Payment credential is malformed, matching the retry behavior of ChargeMiddleware and VerifyOrChallenge. (by @Crazy, [#132](https://github.com/tempoxyz/mpp-go/pull/132))
- Added `mpp.ErrCredentialReplayed`, a 403 `verification-failed` error, and used it for Tempo charge credentials whose payment was already used (replayed transaction hashes and proofs, and sponsored claims held by another request). Servers answer it without a `WWW-Authenticate` challenge, so auto-paying clients do not pay again. Replayed transaction credentials get this error before any chain-state simulation, so a payment that already moved the payer's funds is not answered with a fresh challenge. (by @BrendanRyan, [#223](https://github.com/tempoxyz/mpp-go/pull/223))
- Update Go dependencies in the weekly Dependabot batch. (by @dependabot[bot], [#109](https://github.com/tempoxyz/mpp-go/pull/109))
- Update Go dependencies in the weekly Dependabot batch. (by @dependabot[bot], [#109](https://github.com/tempoxyz/mpp-go/pull/109))
- Update Go dependencies in the weekly Dependabot batch. (by @dependabot[bot], [#109](https://github.com/tempoxyz/mpp-go/pull/109))
- Batch routine dependency updates weekly and automatically merge patch and minor
- updates after all pull request checks pass. (by @BrendanRyan, [#104](https://github.com/tempoxyz/mpp-go/pull/104))
- Raised the Authorization and Payment credential size limit from 16 KiB to 64 KiB, matching mppx. A credential echoes its challenge, so credentials for challenges with large `request` or `opaque` values were rejected even though mppx accepts them. Oversized values are still rejected before scheme extraction and decoding. Challenge and receipt limits are unchanged.
- Upgrade servers before clients. An older mpp-go server rejects credentials over 16 KiB, and a Tempo hash-credential client broadcasts its payment before the server sees the credential, so an upgraded client paying an older server can pay without being served. (by @BrendanRyan, [#212](https://github.com/tempoxyz/mpp-go/pull/212))
- Added `FeePayerPolicy.RejectKeyAuthorization` so a Tempo fee sponsor can refuse sponsored transactions that install a new access key. Key authorizations remain allowed by default. (by @BrendanRyan, [#218](https://github.com/tempoxyz/mpp-go/pull/218))
- Accept Tempo CLI fee-payer credentials signed by keychain access keys. (by @BrendanRyan, [#136](https://github.com/tempoxyz/mpp-go/pull/136))
- Return a fresh `WWW-Authenticate: Payment` challenge when payment credential verification fails, allowing clients to retry with the current challenge. (by @PranjalPaliwal, [#74](https://github.com/tempoxyz/mpp-go/pull/74))
- Keep the `Payment-Receipt` and `Cache-Control: private` headers on gin responses that call `Flush` before writing the body, such as streaming responses. (by @BrendanRyan, [#232](https://github.com/tempoxyz/mpp-go/pull/232))
- Allow push-mode hash credentials for Tempo charge challenges with an explicit memo, matching the application-provided correlation value exactly during receipt verification. (by @BrendanRyan, [#142](https://github.com/tempoxyz/mpp-go/pull/142))
- Look up a hash credential's funding currency before recording the transaction hash as used, so a slow or failed lookup cannot consume the hash without delivering a receipt. (by @BrendanRyan, [#228](https://github.com/tempoxyz/mpp-go/pull/228))
- Decode a bare `0x` (and empty) hex quantity as zero in `ParseHexUint64`, matching `ParseHexBigInt` so both JSON-RPC integer decoders agree on zero-value forms returned by lenient nodes. (by @Salad, [#91](https://github.com/tempoxyz/mpp-go/pull/91))
- Unexpected (non-`mpp.PaymentError`) failures from an intent's verification or settlement now return a 500 `internal-payment-error` problem with a fixed detail, instead of a 402 `verification-failed` problem that echoed the internal error message. Added `mpp.ErrInternalPayment` and `mpp.ErrorTypeInternalPayment`. (by @BrendanRyan, [#217](https://github.com/tempoxyz/mpp-go/pull/217))
- Use RFC 8785 JSON Canonicalization Scheme (JCS) for challenge-bound request and opaque values, keeping challenge IDs reproducible across SDKs for Unicode data and JCS number formatting. (by @BrendanRyan, [#144](https://github.com/tempoxyz/mpp-go/pull/144))
- Use the changelogs action's locked install so release builds honor its committed dependency versions. (by @DerekCofausper, [#207](https://github.com/tempoxyz/mpp-go/pull/207))
- Reject calldata with a non-hex amount field in `MatchTransferCalldata` instead of silently treating it as a zero amount. The `big.Int.SetString` success flag was previously ignored, so malformed calldata that passed the selector and length checks could be parsed as `amount = 0` and spuriously match a zero-amount `ChargeRequest`. (by @BrendanRyan, [#236](https://github.com/tempoxyz/mpp-go/pull/236))
- Accept legacy challenge descriptions containing unescaped quotes. (by @BrendanRyan, [#105](https://github.com/tempoxyz/mpp-go/pull/105))
- Reject a negative `decimals` in `ParseUnits` (and thus `TransformUnits`) instead of panicking on the fractional-part slice. (by @Alex, [#87](https://github.com/tempoxyz/mpp-go/pull/87))
- Add `mpp.FormatAuthorizationStrict` and preflight Tempo hash credential size before submitting a transaction. Fiber charge middleware now reads streamed request bodies within the 4 MiB limit and closes connections after oversized or failed reads.
- When `EnableChallengeNonce` is enabled, server-issued challenges include a random, HMAC-bound `_mpp_nonce` in opaque metadata, including when an explicit expiry is reused. This metadata key is reserved. Composed offer selection still compares application metadata. Previously issued challenges remain valid until their existing expiry; low-level `mpp.NewChallenge` remains deterministic.
- Unique challenges prevent unrelated callers from obtaining identical challenges, but do not authenticate the redeemer of a stolen complete credential. Applications requiring caller identity must bind trusted session/account context through `ChargeParams.Meta` and enforce their own authorization. Keep payment credentials confidential and use a shared atomic replay store across replicas.
- Nonce issuance is opt-in: first roll out the default `EnableChallengeNonce: false` to every replica, then set `ChargeParams.EnableChallengeNonce: true` (or `VerifyParams.EnableChallengeNonce`) after every verifier is upgraded. The default preserves legacy challenge construction but retains shared-challenge collision risk until operators enable issuance. Old verifiers reject nonced hash payments after submission, so enabling before all replicas are ready is unsafe. Version-sticky retries are an alternative. Transient verification failures reissue the authenticated challenge, preserving client credential reuse; invalid-payload failures still issue fresh challenges. Strict formatting propagates serialization errors. (by @BrendanRyan, [#210](https://github.com/tempoxyz/mpp-go/pull/210))
- Echo a challenge's `opaque` parameter exactly as the issuer encoded it. Parsing decoded `opaque` into a map and formatting re-encoded it as canonical JSON, so a non-canonical value (for example from an `mppx` server that sets `opaque` directly) changed in the `WWW-Authenticate` header and in the credential's challenge echo, and the issuer's challenge-ID check rejected the credential. The issuer's encoding now also survives `Challenge` and `Credential` JSON round trips, where it is written as a base64url string, and `Challenge.Verify` checks the ID against it. (by @BrendanRyan, [#229](https://github.com/tempoxyz/mpp-go/pull/229))
- Stopped reading `HOST` and `HOSTNAME` in `DetectRealm`. Container runtimes set `HOSTNAME` per replica, so replicas issued challenges under different realms and rejected each other's credentials. Set `MPP_REALM` to keep a host-based realm. (by @BrendanRyan, [#234](https://github.com/tempoxyz/mpp-go/pull/234))
- Omit `Payment-Receipt` from redirect (3xx) downstream responses. #153 already withheld receipts for 4xx/5xx; net/http, Gin, Echo, and Fiber now attach receipts only for 2xx, matching mpp-rs #399 and closing the remaining gap in #146. (by @KutluhanETH, [#165](https://github.com/tempoxyz/mpp-go/pull/165))
- Tempo charge now recovers a transaction credential whose broadcast returned an RPC error but was confirmed anyway: it looks up the receipt once (without rebroadcasting) and, when it succeeded and matches the charge, completes the payment instead of failing it. (by @BrendanRyan, [#222](https://github.com/tempoxyz/mpp-go/pull/222))
- Refresh shared GitHub Actions pins to the latest verified release. (by @ShanedaSilva, [#174](https://github.com/tempoxyz/mpp-go/pull/174))
- Update shared GitHub Actions and workflows to the 2026-09-25 release. (by @ShanedaSilva, [#173](https://github.com/tempoxyz/mpp-go/pull/173))
- Reject a bare `"."` amount instead of parsing it as zero. `ParseUnits(".", d)` returned `0` and `NormalizeChargeRequest` normalized `Amount: "."` to `"0"`, turning a charge into a zero-amount one that a proof credential satisfies without any transfer. (by @BrendanRyan, [#235](https://github.com/tempoxyz/mpp-go/pull/235))
- Reject Tempo charge payments whose split transfers carry an attribution memo bound to a different challenge or realm. Previously a split without a configured memo accepted any memo, so one split payment could carry attribution for two challenges and settle both once the first replay marker expired. Plain transfers and non-attribution memos are still accepted on splits. (by @BrendanRyan, [#219](https://github.com/tempoxyz/mpp-go/pull/219))
- Reject empty required auth-params (`id`, `realm`, `method`, `intent`, `request`) in `FormatAuthenticateStrict`; an empty value was previously omitted from the header, producing a `WWW-Authenticate` challenge that `ParseChallenge` itself rejects. The lenient `FormatAuthenticate` path is unchanged. (by @BrendanRyan, [#240](https://github.com/tempoxyz/mpp-go/pull/240))
- Reject invalid advertised credential header names when creating or strictly formatting challenges. (by @BrendanRyan, [#239](https://github.com/tempoxyz/mpp-go/pull/239))
- Reject reused non-sponsored transaction credentials before receipt verification, including concurrent submissions.
- A transaction reservation remains consumed if receipt lookup fails after submission; retrying that credential no longer authorizes fulfillment. (by @BrendanRyan, [#156](https://github.com/tempoxyz/mpp-go/pull/156))
- Stopped sending idempotency keys on Tempo relay broadcasts, so a cached relay receipt can no longer authorize a reused credential again; the relay consumes each credential once. When the broadcast exchange fails, the 402 now carries the settlement_unknown detail code so apps can reconcile the outcome separately instead of re-running the protected operation. (by @BrendanRyan, [#225](https://github.com/tempoxyz/mpp-go/pull/225))
- Reject payment receipts that omit the `method` or `timestamp` field when parsing. Both are required base receipt fields per draft-ietf-httpauth-payment §5.3 and the canonical mppx schema; previously an incomplete receipt parsed successfully with an empty method and zero timestamp. (by @Erhnysr, [#113](https://github.com/tempoxyz/mpp-go/pull/113))
- Run the required GitHub Actions scan on every pull request to prevent missing checks from blocking merges. (by @BrendanRyan, [#163](https://github.com/tempoxyz/mpp-go/pull/163))
- Add a `requiresAuth` server option that advertises `header="Payment-Authorization"` so Payment credentials can coexist with ordinary `Authorization`. (by @RyanAubrey, [#143](https://github.com/tempoxyz/mpp-go/pull/143))
- Harden CI jobs and add dependency scanning for pull requests. (by @ShanedaSilva, [#161](https://github.com/tempoxyz/mpp-go/pull/161))
- Reject ambiguous challenge ID fields and omit payment receipts from failed downstream responses. (by @BrendanRyan, [#153](https://github.com/tempoxyz/mpp-go/pull/153))
- Shared one in-flight signing between concurrent Tempo charge `CreateCredential` calls for the same challenge, so they cannot produce two independently settleable transactions. (by @BrendanRyan, [#224](https://github.com/tempoxyz/mpp-go/pull/224))
- Require sponsored transactions to retain at least 15 seconds of validity during validation, before co-signing, and before broadcasting. (by @BrendanRyan, [#193](https://github.com/tempoxyz/mpp-go/pull/193))
- Reserve sponsored charge transactions by the hash of the payer-signed envelope instead of the challenge ID, so distinct payers answering the same challenge are no longer rejected as replays. `tempo.ChargeSponsoredChallengeStoreKey` is replaced by `tempo.ChargeSponsoredTransactionStoreKey`.
- Replay keys now use the verified payer and canonical sender signing payload. Existing challenge reservations remain honored. Quiesce old sponsor replicas before enabling the new version; mixed-version concurrent admission is not supported. Retain the shared replay store across the upgrade. (by @BrendanRyan, [#201](https://github.com/tempoxyz/mpp-go/pull/201))
- Widened the sponsored (fee-payer) Tempo charge validity window and enforced the 15 second floor on both sides, to absorb clock skew between clients and servers. The client now sets the expiring-nonce `valid_before` to now + 60 seconds (`tempo.SponsoredValidBeforeWindow`, was 25), computed just before signing and capped at 15 seconds past the second after the challenge expiry, so any credential that reaches the server before the challenge expires keeps the server's 15 second minimum remaining validity; with a long challenge this leaves about 45 seconds for clock skew, signing and round trips. The client refuses, before authorizing or signing, a sponsored challenge that expires less than 15 seconds from now (`ErrSponsoredChallengeExpiresTooSoon`), and its transport skips such a challenge when another one is offered. The Tempo server method refuses to issue a nonzero sponsored charge challenge whose `Expires` is less than 15 seconds after issuance; zero-amount (proof) charges and requests carrying a credential are not affected. `tempo.FeePayerWindow` is deprecated in favour of `tempo.SponsoredValidBeforeWindow`. Clients should upgrade alongside servers. (by @BrendanRyan, [#227](https://github.com/tempoxyz/mpp-go/pull/227))
- Reject malformed `WWW-Authenticate: Payment` auth-param lists instead of silently accepting trailing bare parameters or missing separators. (by @MarkHarrison, [#92](https://github.com/tempoxyz/mpp-go/pull/92))
- Strip CR and LF characters in the default `FormatAuthenticate` path so a `Challenge` field containing `\r\n` (e.g. `Description`, `Realm`) can no longer split the `WWW-Authenticate` header and inject a response. `FormatAuthenticateStrict` continues to reject such values with an error. (by @Tleao, [#86](https://github.com/tempoxyz/mpp-go/pull/86))
- Use the bootstrapped Tempo localnet image for reproducible integration tests. (by @BrendanRyan, [#129](https://github.com/tempoxyz/mpp-go/pull/129))
- Expose public split-intent interfaces and support non-mutating validation with the built-in Tempo charge intent. (by @BrendanRyan, [#137](https://github.com/tempoxyz/mpp-go/pull/137))
- Refuse standalone `Transport` auto-pay after a redirect. A `Transport` used with a bare `http.Client` (no `CheckRedirect`) had none of `Client.Do`'s cross-origin redirect protection, so a redirect to an attacker origin could be auto-paid. The Transport now fails closed on any redirect-produced request when no trusted origin is pinned in the context. (by @Mattew, [#84](https://github.com/tempoxyz/mpp-go/pull/84))
- Preserve Unicode in challenge auth-params by encoding non-Latin-1 text as UTF-16 escapes and decoding those escapes while parsing. (by @BrendanRyan, [#168](https://github.com/tempoxyz/mpp-go/pull/168))
- Update shared GitHub Actions workflow and secure-runner pins to the latest reviewed revision. (by @DerekCofausper, [#164](https://github.com/tempoxyz/mpp-go/pull/164))
- Update shared GitHub Actions and reusable workflow pins. (by @ShanedaSilva, [#170](https://github.com/tempoxyz/mpp-go/pull/170))
- Update release automation to reconcile revoked GitHub STS tokens with the service ledger. (by @ShanedaSilva, [#148](https://github.com/tempoxyz/mpp-go/pull/148))
- Reject unsupported Tempo client credential types during method construction instead of silently treating them as transaction credentials. (by @BrendanRyan, [#241](https://github.com/tempoxyz/mpp-go/pull/241))
- Reject non-hexadecimal 32-byte memos in `EncodeTransferWithMemo` instead of producing invalid Tempo calldata. (by @MarkHarrison, [#100](https://github.com/tempoxyz/mpp-go/pull/100))
- Run Cyclops warden reviews on same-repo PR pushes and keep following a PR after an authorized plain audit command, including drafts. (by @DerekCofausper, [#196](https://github.com/tempoxyz/mpp-go/pull/196))
- `server.WritePaymentError` and the Fiber `WritePaymentError` now answer an error that is not an `mpp.PaymentError` with a 500 `internal-payment-error` problem and a fixed detail, instead of a 402 `verification-failed` problem that echoed the error's text to the client. (by @BrendanRyan, [#242](https://github.com/tempoxyz/mpp-go/pull/242))
- Require proof credentials for zero-amount sponsored requests, including alternate zero encodings and surrounding whitespace, before signing or broadcasting a transaction. (by @BrendanRyan, [#192](https://github.com/tempoxyz/mpp-go/pull/192))

## `github.com/tempoxyz/mpp-go@0.3.0`

### Minor Changes

- Add `Hint` field to `PaymentError` problem details. `PaymentRequired`, `MalformedCredential`, and `MethodUnsupported` errors now include a default hint pointing users to wallet documentation. (by @bensandler-stripe, [#73](https://github.com/tempoxyz/mpp-go/pull/73))

### Patch Changes

- Preserve `subscriptionId` when parsing and formatting payment receipts. (by @Osraka, [#81](https://github.com/tempoxyz/mpp-go/pull/81))
- Use the shared Tempo workflow to publish pull request audit events. (by @Mablr, [#82](https://github.com/tempoxyz/mpp-go/pull/82))
- Fix Tempo receipt verification so paired TransferWithMemo logs cannot reuse the same base Transfer log during deduplication. (by @BrendanRyan, [#77](https://github.com/tempoxyz/mpp-go/pull/77))

## `github.com/tempoxyz/mpp-go@0.2.0`

### Minor Changes

- Bind server charge challenges to request bodies and framework route scope. (by @figtracer, [#55](https://github.com/tempoxyz/mpp-go/pull/55))

### Patch Changes

- Convert Go tests to use testify assertions. (by @BrendanRyan, [#48](https://github.com/tempoxyz/mpp-go/pull/48))
- Run the pull request changelog check with read-only permissions so forked PRs can pass after adding a changelog. (by @BrendanRyan, [#71](https://github.com/tempoxyz/mpp-go/pull/71))
- Reject credentials that omit `expires` when verifying challenges with the default expiry policy. (by @EfeBaranDurmaz, [#39](https://github.com/tempoxyz/mpp-go/pull/39))
- Reject padded Tempo transfer calldata by requiring exact TIP-20 ABI lengths during shared calldata matching and server-side transaction validation. (by @BrendanRyan, [#70](https://github.com/tempoxyz/mpp-go/pull/70))
- Align middleware invalid-challenge test expectations with the core problem details status code. (by @BrendanRyan, [#72](https://github.com/tempoxyz/mpp-go/pull/72))
- Align spec-listed MPP Problem Details type URIs with the canonical `https://paymentauth.org/problems/` base URI, and return 402 for malformed credentials and invalid challenges. (by @PranjalPaliwal, [#67](https://github.com/tempoxyz/mpp-go/pull/67))
- Reject requests that include multiple `Authorization: Payment` credentials instead of silently selecting the first credential. (by @PranjalPaliwal, [#66](https://github.com/tempoxyz/mpp-go/pull/66))
- Mark paid server responses that include `Payment-Receipt` as `Cache-Control: private`. (by @EfeBaranDurmaz, [#37](https://github.com/tempoxyz/mpp-go/pull/37))
- Wallet-bind Tempo zero-amount proofs to close cross-account replay. The EIP-712 `Proof` message now leads with the payer `account` address (then `challengeId`, `realm`) and the MPP domain version is `"3"`. Verifiers rebuild the digest from the credential `source`, so client and server must both use v3. `ProofTypedDataHash` now takes an `account common.Address`; `ProofTypedData` exposes the typed data.
- Note: v3 is not yet interoperable with the mppx (TypeScript) SDK, which still uses v2 (`Proof = [challengeId, realm]`, no `account`). (by @stevencartavia, [#57](https://github.com/tempoxyz/mpp-go/pull/57))

## `github.com/tempoxyz/mpp-go@0.1.2`

### Patch Changes

- Reject CR/LF in `WWW-Authenticate` challenge formatting and built-in server challenge responses. (by @EmmaJamieson-Hoare, [#49](https://github.com/tempoxyz/mpp-go/pull/49))

## `github.com/tempoxyz/mpp-go@0.1.1`

### Patch Changes

- Harden Tempo charge verification by rejecting mismatched challenge chain IDs, requiring expiring challenge echoes, and reserving transaction hashes before non-sponsored broadcasts. (by @EmmaJamieson-Hoare, [#43](https://github.com/tempoxyz/mpp-go/pull/43))

## `github.com/tempoxyz/mpp-go@0.1.0`

### Minor Changes

- Initial public release of `mpp-go`, the Go SDK for the [Machine Payments Protocol](https://mpp.dev).
- ### Added
- `ComposeMiddleware` for multi-method routes with automatic method selection
- Web framework adapters for Gin, Echo, and Chi
- JSON codecs for challenges and credentials
- Tempo charge proof support and hardened charge flow
- Cross-SDK challenge test vectors and example parity tests
- Integration tests against a live Tempo container in CI
- ### Changed
- Streamlined Tempo charge setup with config-based constructors
- Simplified public API and tooling
- Hardened payment challenge verification
- Bumped go-ethereum from 1.17.0 to 1.17.2 (by @BrendanRyan, [#18](https://github.com/tempoxyz/mpp-go/pull/18))

All notable changes to this project will be documented in this file.

## [Unreleased]

### Added

- `ComposeMiddleware` for multi-method routes with automatic method selection
- Go web framework adapters for Gin, Echo, and Chi
- JSON codecs for challenges and credentials
- Tempo charge proof support and hardened charge flow
- Cross-SDK challenge test vectors and example parity tests
- Integration tests against live Tempo container in CI

### Changed

- Streamlined Tempo charge setup with config-based constructors
- Simplified public API and tooling
- Hardened payment challenge verification
- Bumped go-ethereum from 1.17.0 to 1.17.2

## [0.1.0] - 2025-03-18

- Initial release
