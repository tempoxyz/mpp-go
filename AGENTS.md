# mpp-go

Go SDK for the Machine Payments Protocol (the "Payment" HTTP Authentication Scheme): client and server for the HTTP 402 flow, Tempo charge, MCP transport and adapters for net/http, Gin, Echo and Fiber. Module path: `github.com/tempoxyz/mpp-go`.

## Commands

```bash
make test                    # go test -race -shuffle=on -count=1 ./... (unit tests, as CI)
go build ./examples/...      # build every example (CI; also make build_examples)
make check                   # go mod verify, gofmt check, go vet, go test
make lint                    # golangci-lint v2 (.golangci.yml), new issues since origin/main only (as CI)
make lint-all                # golangci-lint, every issue including existing ones
make mod-check               # go mod tidy -diff && go mod verify
make vuln                    # govulncheck ./...
make fix                     # gofmt -s -w . && go mod tidy
make integration             # live integration tests in tests/ (Docker, or TEMPO_RPC_URL)
make fuzz FUZZTIME=60s       # every Fuzz* target under pkg/ (CI: nightly, fuzz.yml)
docker compose up -d --wait  # start the local Tempo localnet, wait until healthy
go run ./examples/charge-basic  # run one example against it
```

Run one test with `go test -run '^TestName$' ./pkg/server`, and one fuzz target with `go test -run='^$' -fuzz='^FuzzParseChallenge$' -fuzztime=30s ./pkg/mpp`. Unit tests need nothing external. The live tests in `tests/` (build tag `integration`) need Docker or a running node; see Testing.

CI (`.github/workflows/ci.yml`) runs unit tests on the minimum Go version in go.mod (`go` line, with `GOTOOLCHAIN=local`) and on the latest stable release, checks gofmt, `go vet`, `go mod tidy -diff` and `go mod verify`, and cross-compiles for darwin and windows. Install golangci-lint v2 to run `make lint`; CI reports only issues on lines a change touches, so don't reformat untouched code to fix existing findings. Other workflows: `smoke-cross-sdk.yml`, `govulncheck.yml` and `changelogs.yml`. mpp-tools' daily SDK Conformance Monitor runs the cross-SDK conformance suite against `main` with the `go` adapter and opens a `conformance-failure` issue in tempoxyz/mpp-tools when it fails; this repository's CI does not run it. Protocol changes add or update vectors there.

## Layout

```
pkg/
├── client/          # Generic HTTP 402 retry transport
├── mcp/             # MPP over MCP for the official MCP Go SDK (matches mppx/mcp)
│   ├── client/      # Payment-aware MCP client middleware
│   ├── jsonrpc/     # Charge/Compose for raw MCP JSON-RPC messages (mppx Transport.mcp())
│   └── server/      # Charge/Compose for MCP tool handlers
├── mpp/             # Protocol primitives (Challenge, Credential, Receipt, parsing, hmac.go)
├── store/           # Key-value Store every method shares (mppx Store: Get, Put, Delete): Put options, MemoryStore, AtomicStore, TryClaim
├── server/          # Generic challenge-or-verify flow (flow.go); echo/, fiber/, gin/ adapters
├── internal/        # mpptest (test Challenges and headers), tempoproof (Tempo proof origin check), storecas (store compare-and-swap loop), paymentlifecycle (client payment lifecycle)
└── tempo/           # Tempo blockchain support (store aliases, constants, RPC helpers)
    ├── client/      # Tempo charge client method
    ├── redisstore/  # Redis replay Store (own package: pkg/tempo does not link go-redis)
    ├── sqlstore/    # SQL (Postgres, SQLite) replay Store on database/sql (own package, no driver)
    ├── server/      # Tempo charge server method
    └── internal/    # rpccache (RPC clients cached per method)
internal/
├── expiring/        # mppx's `mppx:expiring` record; here, not in pkg/internal, so the tests module can import it
├── storetest/       # Contract tests every Store runs (pkg/store, tests/redisstore, tests/sqlstore)
├── localnet/        # WaitReady: wait until a Tempo node builds current blocks
└── serverevents/    # PaymentFailed reporting for transports that reject before Charge
examples/            # Runnable servers and clients (charge-basic, charge-mcp, gin, echo, fiber...); internal/devnet
tests/               # Nested module of live integration tests; tempotest/ wraps the Tempo localnet container; redisstore/, sqlstore/ test the Stores
.changelog/          # One release note per PR
```

## Conventions

### Imports

Use bare package names: do not alias `pkg/server` as `mppserver` or `pkg/client` as `mppclient`. The Tempo-specific packages already use the `charge` alias, so there is no conflict:

```go
// Good
import (
    "github.com/tempoxyz/mpp-go/pkg/server"
    charge "github.com/tempoxyz/mpp-go/pkg/tempo/server"
)

payment, err := server.New(method, realm, secret)

// Bad
import (
    mppserver "github.com/tempoxyz/mpp-go/pkg/server"
)

payment, err := mppserver.New(method, realm, secret)
```

When a local variable would shadow the package name, use a short variable name (`c`, `srv`) instead of aliasing the import.

Exception: internal library code in `pkg/tempo/server`, `pkg/tempo/client`, `pkg/mcp/server` and `pkg/mcp/client` must use `mppserver`/`mppclient` aliases because the file's own package name (`server`/`client`) would conflict.

### API compatibility

An incompatible change to an exported API under `pkg/` needs a `.changelog/*.md` entry declaring `github.com/tempoxyz/mpp-go: minor` (or `major`). Before v1, a breaking change is a minor bump. Prefer a compatible change: add rather than remove or rename, and mark old APIs `// Deprecated:`. CI doesn't check this, so compare the API locally with `apidiff` when a change touches exported names:

```bash
go install golang.org/x/exp/cmd/apidiff@v0.0.0-20261014143641-f0251eb4aa3e
git worktree add --detach /tmp/mpp-go-base origin/main
(cd /tmp/mpp-go-base && apidiff -m -w /tmp/base.api github.com/tempoxyz/mpp-go)
apidiff -m -w /tmp/head.api github.com/tempoxyz/mpp-go
apidiff -m -incompatible /tmp/base.api /tmp/head.api   # lines under ./pkg/ are breaking
git worktree remove /tmp/mpp-go-base
```

### Deprecated APIs

No deprecated APIs remain: the ones the SDK improvement plan replaced were removed in one minor release (`.changelog/remove-deprecated-apis.md`), the last ones, kept for the mpp-tools conformance adapter and the READMEs, in the next (`.changelog/remove-remaining-deprecated-apis.md`), and the counterparts of the APIs mppx removed in its `feat!: remove deprecated APIs` release (`.changelog/remove-mppx-deprecated-apis.md`: `IntentHooks.Verify`, `Mpp.VerifyCredential`, `ChallengeRebuilder`, `ZoneCredentialGrace` and the MCP client's `OnPaymentRequired`) after that. Tests of a deprecated API mark each use with `//lint:ignore SA1019` and `//nolint:staticcheck`. Before removing an API marked `// Deprecated:`, check that the mpp-tools Go conformance adapter (`tempoxyz/mpp-tools/conformance/adapters/go`), which mpp-tools' daily conformance run builds against this SDK's `main`, and the READMEs no longer use it. `staticcheck -checks SA1019 ./...` reports nothing; tests build Challenges and headers with `pkg/internal/mpptest`.

### READMEs

Do not update README files (the root README.md or any example README) unless explicitly asked to. Document new APIs in Go doc comments, AGENTS.md and the changelog instead.

### Changelogs

Every PR adds a release note as a new Markdown file under `.changelog/` (singular); do not use `.changelogs/` or edit `CHANGELOG.md` directly. Use the full Go module path in frontmatter:

```markdown
---
github.com/tempoxyz/mpp-go: patch
---

Description of the change.
```

## Architecture

mpp-go provides abstractions for the complete HTTP 402 payment flow, client and server, in two layers.

### Core abstractions

1. **`server.Mpp`**: top-level payment handler. Groups a `Method` with realm and secret, handles the HTTP 402 flow (Challenge/Credential parsing, header serialization, verification).
2. **`server.Method`**: a payment method definition. Each method provides intents (for example `charge`) and builds Challenge requests with method-specific parameters.

```
┌────────────────────┐       ┌────────────────┐
│    server.Mpp      │ 1   1 │ server.Method  │
│    (handler)       ├───────┤  (definition)  │
└────────────────────┘ has   └────────────────┘
│ payment            │       │ tempo/charge   │
└────────────────────┘       └────────────────┘
```

```
Client (client.Client)                              Server (server.Mpp)
   │                                                   │
   │  (1) GET /resource                                │
   ├──────────────────────────────────────────────────>│
   │                                                   │
   │             (2) server.Charge(request, { ... })   │
   │                   402 + WWW-Authenticate: Payment │
   │<──────────────────────────────────────────────────┤
   │                                                   │
   │  (3) method.CreateCredential(challenge)           │
   │                                                   │
   │  (4) GET /resource                                │
   │      Authorization: Payment <credential>          │
   ├──────────────────────────────────────────────────>│
   │                                                   │
   │               (5) server.Charge(request)          │
   │                                                   │
   │               (6) 200 OK                          │
   │                   Payment-Receipt: <receipt>      │
   │<──────────────────────────────────────────────────┤
```

### Primitives

Low-level data structures in `pkg/mpp` that compose into the core abstractions:

- **`Challenge`**: server-issued payment request (`WWW-Authenticate`). Contains `ID`, `Realm`, `Method`, `Intent`, `Request`, and optional `Expires`/`Digest`.
- **`Credential`**: client-submitted payment proof (`Authorization`). Contains the `Challenge` echo, `Payload` (method-specific proof), and optional `Source` (payer identity).
- **`Receipt`**: server-issued settlement confirmation (`Payment-Receipt`). Contains `Status`, `Method`, `Timestamp`, and `Reference`.

Each type has one canonical Parse/Format pair:

| Type | Parse | Format |
| --- | --- | --- |
| `Challenge` | `ParseChallenge` | `FormatChallenge(c) (string, error)`, writes `c.Realm` |
| `Credential` | `ParseCredential` | `FormatCredential(c) (string, error)` |
| `Receipt` | `ParseReceipt` | `FormatReceiptWithError(r) (string, error)` |

- Create Challenges with `NewChallengeWithError` and check an echoed ID with `(*Challenge).VerifyID(secret)`, which binds `c.Realm`; also compare `c.Realm` with the realm you expect, which VerifyID does not. The binding itself is in `pkg/mpp/hmac.go` (`generateChallengeID`). Tests build fixed Challenges with `mpptest.NewChallenge`, which panics on an error.
- The Format functions reject what their Parse counterpart rejects (missing or invalid fields, a receipt status other than "success", oversized headers), so the SDK never emits a header its own parser refuses.
- Quoted auth-params read as RFC 9110 quoted-pairs (`\u00e9` reads `u00e9`), as in mppx and pympp. `FormatChallenge` rejects characters above U+00FF in every auth-param but `description`, which keeps its `\uXXXX` escape. A Challenge parsed with a `\uXXXX` escape in an auth-param the challenge ID binds (not `method`, `description` or an unknown extension), as servers before quoted-pair parsing wrote, reports `Challenge.LegacyUnicodeEscape()`: `FormatChallenge` refuses it, and the HTTP Transport, `client.SelectChallengeCandidates` and the Tempo client's `CreateCredential` refuse to pay it with `mpp.ErrLegacyUnicodeEscapedChallenge` (the Transport also matches `client.ErrNoMethodFound` when nothing else is payable). JSON marshaling omits the flag.
- Responses: `ChallengesFromResponse` and `ReceiptFromResponse`. Expiry: `ExpiresIn`, `ParseExpires`, `CheckExpires`. Body digests: `ComputeBodyDigest`, `VerifyBodyDigest`. Amounts: `ParseAmount` (`*big.Int`). Intents: `IntentCharge`, `IntentSession`.
- Match problem types with `errors.Is(err, mpp.ErrorTypeX)`: `PaymentError` implements `Is` for `ErrorType` targets. Match a specific error with its stable code, `mpp.ErrorCode(err)` (`PaymentError.Code`, derived from the type by `ErrorType.Code` as mppx does), such as `credential_replayed` for a replay that shares the invalid-challenge type.
- Servers write every 402 and problem response with `server.WritePaymentResponse(w, err, challenges...)` (Fiber: `fiberadapter.WritePaymentResponse(c, err, challenges...)`); it is the only writer.

### Server charge flow

- For a fixed price, use `payment.ChargeFunc(amount, handler)`, equivalent to `ChargeMiddleware` with only `Amount` set. In the handler, `server.PaymentFromRequest(r)` returns the Credential, Receipt and a boolean indicating a Credential is present. Custom intents can return a nil Receipt.
- One unexported, framework-neutral flow (`pkg/server/flow.go`) runs every charge: `ChargeMiddleware` is `ComposeMiddleware` with one offer, and the Gin, Echo and Fiber adapters call `(*Mpp).ChargeRequest` or `ComposeRequest` with their route scope, then write the result with `(*ChargeResult).ServeHTTP` (Fiber through a fasthttp-backed `http.ResponseWriter`). Only serving a verified payment (receipt deferral, context values) is framework-specific.
- HTTP handlers: `res, err := payment.ChargeRequest(r, params)`, then `res.ServeHTTP(w, r)` for every result before writing anything: it writes the 402 or problem response when `err != nil || res.IsChallenge()`, and otherwise sets `Payment-Receipt` and `Cache-Control: private` for the resource the handler then writes. Other transports (MCP) use `Charge(ctx, params)` with the Credential in `params`, or `server.Compose(ctx, authorization, offers...)` (`Offer` is an alias of `ComposeConfig`).
- Route identity (`ChargeParams.Identity`, `IdentityVerifier`, `AnyOf`, mppx's route identity) runs in `serveRequest` before any Challenge or Credential: each verifier once per request (by pointer), a panic is `unavailable`, precedence forbidden > unavailable > invalid > missing, and an `*IdentityError` is written by `WritePaymentResponse` (401/503 `text/plain`, 403 access-denied problem). A verifier with `ReadsAuthorization` needs `WithRequiresAuth(true)`; `Charge`, `Compose(ctx)` and MCP refuse `Identity`, since only the HTTP flow clears it. Handlers read values with `IdentityValueFromContext`.
- `server.New` defaults an empty secret to `MPP_SECRET_KEY`. An empty realm stays empty: the realm is bound into every Challenge, so defaulting it would make upgraded and older replicas reject each other's Challenges; callers who want the environment's realm pass `server.DetectRealm()`.
- Server-wide options: `WithRequiresAuth`, `WithChallengeNonce` and `WithEvents` (mppx's `challenge.created`, `payment.success` and `payment.failed` events). PaymentFailed fires once per distinct `Mpp` for every submitted Credential that is rejected, including one that cannot be parsed (nil Credential), whether it arrives through `Charge`, `ChargeRequest`, the middlewares, `Compose` or MCP `_meta`. Transports in this module report a Credential they reject before `Charge` through `internal/serverevents`. ChallengeCreated fires only for Challenges a response returns, once the whole set is issued and serializes (a composed flow reports them itself, through `chargeWithEvents(..., false)`). Hooks run under `safeCall`: a panic is recovered and ignored.
- Logging: the SDK logs only through `log/slog`'s default logger. `writeProblem` logs the cause of every 500 internal payment error (`mpp: internal payment error`), which the response hides, as mppx logs internal verification errors; the Tempo server's `New` warns when `Config.Recipient` is empty. Tests that capture these swap `slog.Default` and must not call `t.Parallel`.
- Issued Challenges carry a random `_mpp_nonce` (16 bytes, base64url without padding) in their opaque metadata by default, the key every MPP SDK uses; `WithChallengeNonce(false)` (or `VerifyParams.DisableChallengeNonce`) turns it off. Verification also accepts the legacy `_mppx_nonce` (issued by mppx and releases 0.7.0 to 0.9.0) and no nonce, ignores both keys when matching opaque metadata against the route's, and both stay reserved in `ChargeParams.Meta`.
- Credential header (`header` auth-param): a received Challenge (`ParseChallenge`, JSON) may only omit it (Authorization, also a JSON `null`) or select `Payment-Authorization` (any case, kept as received so the echo and challenge ID match; `CredentialHeader` returns it canonically); any other value, including an explicit `Authorization` or empty, fails with `mpp.ErrUnsupportedCredentialHeader`, and `ChallengesFromResponse`, `MCPPaymentRequiredData` and the clients skip that Challenge and pay another (when none is left, the MCP client fails with `client.ErrNoMethodFound` before any Credential is sent; a later round returns the server's answer). Servers re-derive an echoed Challenge's ID with `WithEchoedHeader` (spelling kept), and issue with `WithHeader` (canonical). Locally, `WithHeader`/`VerifyParams.Header` accept `Authorization` (not emitted) and `Payment-Authorization` only; an echoed Credential header follows the received rule.
- `VerifyOrChallenge` checks a Credential in the core specification's order: malformed-credential, then binding, realm, route, opaque metadata and body digest (invalid-challenge), then expiry (payment-expired), then the method, which reports replays (`mpp.ErrCredentialReplayed`: 402 invalid-challenge with a fresh Challenge) before verifying the payment. It refuses a secret shorter than 32 bytes, as `server.New` does.
- Route binding (`requestBindingEqual`, also used to pick a composed offer and a retry offer) compares the echoed request with the route's exactly, except hex `currency` and `recipient` addresses (0x and 40 hex digits, top-level or in `methodDetails`), which compare case-insensitively, as in mppx; the challenge ID still binds the exact echoed request. A request that differs from the echo first goes through its JSON encoding into `map[string]any` (`jsonRequestMap`, numbers exact), so a route request holding Go-typed values (a named string type, a `map[string]string` or struct `methodDetails`) compares in the echo's shape.
- Raw MCP JSON-RPC (`pkg/mcp/jsonrpc`, mppx's `Transport.mcp()`) reads the Credential from `params._meta`, else the root-level `_meta` (`Request.RootMeta`), and ignores it on a notification (a decoded message with no `id` member, recorded by `UnmarshalJSON`; `"id": null` is a request, and so is a `Request` built in Go, with or without `ID`), so the route answers with a Challenge. `pkg/mcp/server` reads only `params._meta`, as mppx's `Transport.mcpSdk()`.
- HTTP flows read every `Authorization` and `Payment-Authorization` value: more than one Payment credential is `400` bad-request with no Challenge; a bare `Payment` scheme counts as absent; a credential over 65536 octets is malformed-credential.
- A composed HTTP flow keeps the header a Credential arrived in: an offer created `WithRequiresAuth` accepts it only from `Payment-Authorization`, any other offer only from `Authorization`. A Credential in a field its Challenge did not select (or no offer reads) is ignored, as if absent: `402` with every offer's Challenges and no problem type, as the core specification requires.
- Lost-response recovery (mppx's PaymentReplay, `pkg/internal/paymentreplay`): HTTP flows capture the request's method, host and request target in the context. For a `GET` or `HEAD`, or a Challenge binding a body digest, whose Challenge carries an issuance nonce, `VerifyOrChallenge` marks the settlement context recoverable, and an intent implementing `paymentreplay.Recoverer` (the Tempo `Intent`, not a Relay) keeps the Receipt of a `transaction`, `hash` or `zone` payment under `mppx:charge:settled:<sha256 of [challenge ID, payload, source]>` until the Challenge's expiry plus `zone.RedemptionGrace`, written with a `Put` whose TTL ends there (mppx's `Store.put` with `ttlMs`). The same Credential for the same request then gets that Receipt once (a replayed or expired error becomes success; one `Update` reads and deletes the record, as mppx's `takeSettled`) without calling PaymentSucceeded; the paid handler runs again, as in mppx, which exposes no recovered flag. Store errors recover nothing; MCP and direct `Charge` calls never recover.
- Secret rotation: `WithPreviousSecretKeys` (`VerifyParams.PreviousSecretKeys`) lists secrets used before a rotation; an echoed Challenge bound with any of them verifies (`boundChallenge` checks every key), and new Challenges use the current secret, as mppx's `secretKey` array.
- HTTPS-only mode (mppx's `requireHttps`, default `MPP_REQUIRE_HTTPS`=1/true): `server.WithRequireHTTPS` makes HTTP flows answer a request that did not use HTTPS (first `X-Forwarded-Proto` value, else TLS or a loopback host) with 400 bad-request and no Challenge; `client.WithRequireHTTPS` fails with `ErrHTTPSRequired` before creating a Credential for a non-HTTPS, non-loopback URL. MCP transports are not covered.
- HTTP flows order the Challenges of a 402 by the request's `Accept-Payment` (`pkg/internal/acceptpayment`, whose parser the client shares): offers it gives `q=0` or does not match are dropped and the rest ordered by q, then server order; a missing or malformed header, or one that accepts no offer, keeps every offer. ChallengeCreated reports only the offers returned.
- An offer serves the intent its `ChargeParams.Intent` names (empty: charge) from the method's `Intents()`, so one route can offer a method's charge and session, as mppx's compose does. A composed flow matches a Credential to the offers of its echoed intent only. Offers of an intent other than charge carry the generic request (amount, currency, recipient, externalId, feePayer, chainId): `ChargeRequestBuilder` and `ChargeOffersBuilder` build charge requests only.
- A Credential for an offered method but an intent or request no offer matches is dispatched to that offer's `Charge`, which answers `402` with retry offers; only a method no offer has gets `400` method-unsupported.
- The route scope is mppx's: a `"GET /route"` string (upper-case method, space, route template, else the request path; never the query) bound into the HMAC-bound opaque metadata as `_mppx_scope` (`ChargeParams.MppxScope`, `ScopeFromHTTPRequest`). Verification compares it with the rest of the application metadata, so a Credential is accepted on any resource of the route it was issued for and rejected on another route. Adapters bind the request's scope only when neither `MppxScope` nor `Meta["_mppx_scope"]` is set (`ChargeParams.WithDefaultScope`); different values in both are a server error, as mppx's `Scope.merge`. Releases before this one bound a `{route, resource, query}` map in the request instead and reject these Challenges.

### Clients and Tempo methods

- HTTP clients: `client.NewHTTPClient(methods, opts...)` returns a standard `*http.Client` (same-origin redirects only, config errors at construction); `client.New` and `NewHTTPTransport` take the same `Option`s. Options include `WithMaxRetries` and `WithOrderChallenges`; a first 402 with no payable Challenge fails with `*client.NoMethodFoundError` (`client.ErrNoMethodFound`, mppx's message), only before any Credential is sent: a 402 after a paid retry is returned; an `OnChallenge` hook that returns `client.ErrPaymentDeclined` before `createCredential` declines without paying and RoundTrip returns the 402 with a nil error; any other hook error is returned and matches `client.ErrPaymentDeclined` (also `mcpclient.ErrPaymentDeclined`), but an `OnChallenge` error returned after `createCredential` succeeded does not; a decline after `createCredential` failed is an error, not a 402. A 402 invalid-challenge answering a sent Credential (caller-set or created) is final: the HTTP Transport returns it, and the MCP client middleware returns a `*mcpclient.ReconciliationError` (`ErrPaymentReconciliationRequired`) holding the sent Credential, since a replayed Credential may already have settled. A payment-outcome-unknown answer to a sent Credential, with or without Challenges (this SDK's MCP server sends none), never pays a Challenge for the rest of the request: a Credential the client created, unless its payment is already on chain (a push Credential), is sent again unchanged, without hooks, up to the retry limit, and again when a later 402 offers the Challenge it answers. When the request still ends without a settled payment, or the Credential is a caller's or a push Credential, the HTTP Transport returns a `*client.PaymentOutcomeUnknownError` and the MCP client middleware a `*mcpclient.ReconciliationError` holding it. A payment-expired answer to a sent Credential (caller-set or created; HTTP 402, MCP -32042 or -32043) pays no new Challenge either, since servers check expiry before the payment, so a settled request sent again after its Challenge expired gets the same answer: the client resends that Credential only when the Challenge it selects from the answer (the first offer that passes the origin checks after ranking and `OrderChallenges`) is the one the Credential answers, and over HTTP only for a Credential the Transport created; being offered among other Challenges is not enough. Otherwise the HTTP Transport returns the 402 and the MCP client middleware returns a `*mcpclient.ReconciliationError` holding the sent Credential, on every exit (a fresh Challenge selected, the retry limit reached, no payable Challenge, every origin rejected) with the server's answer as its cause. Read receipts with `mpp.ReceiptFromResponse`.
- A payment `Transport` never sends through another one: `newTransport` refuses an inner `*Transport` as a configuration error (so `NewHTTPTransport`, `NewHTTPClient` and `Client.Do` with `WithHTTPClient` of a payment client fail), and `RoundTrip` refuses a request whose context carries `enclosingTransportContextKey` for the request's own method, origin and path (`enclosedBy`), which a Transport sets only on the request it hands its inner RoundTripper (not on the contexts hooks and methods receive, from which a Transport also clears an enclosing Transport's mark (`withoutEnclosingMark`), nor on the `resp.Request` it returns: the marked copy is replaced by the request it sent, and any other request the inner set is kept without the mark), so nesting through a wrapper RoundTripper fails before anything is sent or paid, while a request for another target built from that context is sent. A wrapper that changes the request's method, origin or path is not refused, so Transports still share `finalPayments` through the context: a 402 answering a Credential the inner Transport created is marked, and the outer Transport returns it without paying a new Challenge. A caller Credential refused this way is still reported as a `*PaymentOutcomeUnknownError`, since a wrapper may have sent it first. `SelectChallengeCandidates` uses an inner that never sends, so a payment `http.DefaultTransport` does not break it.
- Payment rounds (HTTP `Transport` and MCP client, as mppx's client Fetch): at most 3 Credentials per request (`WithMaxRetries`; fixed for MCP), and only a payment-required answer starts a round (HTTP 402; MCP -32042, -32043 whose `httpStatus` is 402 or absent, or -32602 with an invalid-payload problem). Every round gets a new Credential, even for the Challenge the last request answered (same ID and echoed fields), as mppx's client Fetch and MCP client do for a charge: a Credential the server rejected (such as verification-failed) is not sent again unless payment-outcome-unknown answered it earlier, and a caller's Credential is not reused. Only a round that may not pay resends the last Credential, when the answer offers that same Challenge: after payment-expired or payment-outcome-unknown (see above; the latter needs no offer), for a push Credential, and over HTTP for a paid HEAD request answered without a problem; never after invalid-payload.
- Payment lifecycle (`pkg/internal/paymentlifecycle`, mppx's client `PaymentLifecycle`): the HTTP `Transport` (so `Client`, `NewHTTPClient` and `NewHTTPTransport`) and the MCP client middleware feed one lifecycle per request (waiting, challenged, selected, paying, done) with `challenge`, `answer`, `failed`, `select`, `create`, `send` and `decline` events. `Transition` is a pure table (documented in the package, with the Go-only `Event.ResendOnly` and `Options.AttachedKey`), and `Lifecycle.CreateCredential` is the only call of a method's `CreateCredential` in `pkg/` (`paths_test.go` scans for others): it runs only once the `create` transition allows it, so a helper an `OnChallenge` hook kept from an earlier round creates nothing. Flows keep the data they resend (the Credential, its header) and the errors they return; the lifecycle decides whether a round may create a new Credential, send the last one again or stop. A new flow, or a new rule on when to pay, goes through the table, not through local flags.
- Spending options (mppx's `maxPayment` and `authorize`, `pkg/client/spending.go`): `WithMaxPayment(AssetLimit...)` and `WithAuthorize` check the selected Challenge's request (`RequirementFor`: network `eip155:<methodDetails.chainId>` or the method, currency, atomic amount, recipient), never its description, before any Credential is created, independent of the payment method. Setting either refuses non-charge intents; refusals are `*PaymentLimitExceededError` (`ErrPaymentLimitExceeded`) or the hook's error. The Transport checks the selected offer only: as in mppx, a refusal fails the request and no later offer is paid (offers refused by the origin or digest checks are still skipped before selection). It then returns `*ChallengesRejectedError`, whose message names each refused Challenge and why, as pympp's `NoMethodFoundError` does (`Rejected: tempo.charge: currency … on eip155:42431 is not one of the client's currencies: …`; server values sanitized and cut short), and which unwraps to each refusal. A new payment a `paymentctx.FeeAdder` method reports may add a fee (the Tempo client's Zone withdrawal fee) is checked on its amount while selecting; the method then runs `WithMaxPayment` on the amount plus the live fee and the `WithAuthorize` hook itself just before paying (`paymentctx.Authorize(ctx, fee)`), as mppx checks the selected offer, so a refusal there fails the request rather than falling back to another offer. An `OnChallenge` hook's own Credential is approved for the amount alone. `Requirement.Splits` holds `methodDetails.splits`; a recipient or split it cannot read fails the check. For a Challenge a `paymentctx.Authorizer` method reports it resumes (the Tempo client, for a Zone withdrawal already sent), the method runs the `WithAuthorize` hook itself only if it pays anew (`paymentctx.Authorize`); otherwise the Transport runs it while selecting. Only `methodDetails.chainId` names a Requirement` network.
- A Challenge with a `digest` is paid only for a request whose body (read through `GetBody`, empty when there is none) has that SHA-256 digest, in either encoding `mpp.VerifyBodyDigest` accepts: the Transport refuses any other while selecting, before spending options, hooks or Credentials (`requestDigest.check`, which reads and hashes the body once per request and stops when its context ends; `errChallengeDigestMismatch` in `*ChallengesRejectedError`), so a later matching offer is paid. A body that cannot be read again is not checked, since `cloneRequest` refuses to retry it before paying.
- Method-specific origin rules belong in the method, through `client.OriginValidator`; the generic clients only keep a built-in Tempo proof check for methods that do not implement it (`pkg/internal/tempoproof`). Origins compare with lowercase hosts and default ports dropped (`tempoproof.Origin`).
- Stripe server: a failed charge is a `verification-failed` (Stripe refused, `ChargeError.Outcome` `not_charged`, still matching `mpp.ErrVerification`) or `payment-outcome-unknown` problem caused by a `*chargeserver.ChargeError` (mppx's `StripeChargeError`): its `Code` (`stripe.card_declined`, `stripe.outcome_unknown` and so on) is also the problem's code, and Stripe's fields stay on the server. Only a 4xx with a readable Stripe error that is not an `api_error` or an idempotency conflict is a refusal. `ChargeErrorDetails.Replayed` says Stripe replayed its stored answer for the idempotency key. `Config.Store` (a `store.AtomicStore`, mppx's charge `store`; a `store.MemoryStore` per Method by default; share one across instances) keeps each Credential's charge record under `mppx:stripe:charge:0x<sha256 of challenge ID:SPT>` in mppx's JSON shape (reserved with a 90-second lease, pending, served): every step is one `Update` of that key, as in mppx: a charge is reserved before Stripe sees it (a reservation whose lease ran out becomes pending), an unknown outcome is recorded as pending with `Retry-After`, the same Credential sent again replays Stripe's result for the first request (a refusal Stripe replays, such as a decline, is answered as a replayed Credential, invalid-challenge `credential_replayed`, as in mppx), and a success turns the record served for one request. A fresh request that gets an idempotency conflict (409) is refused as already being processed, as in mppx. A served record is then put again with a TTL ending at its own expiry (`store.PutOptions`, `expiring.WithOwnExpiry`); with the default `MemoryStore`, a pending or reserved record is deleted once it expires.
- Tempo server: construct with `charge.New(charge.Config{...})` and list accepted tokens in `Config.Currencies`. Sponsor fees with `AllowedFeeTokens` and `FeePayerPolicy`; a `FeeToken` must be in an explicit `AllowedFeeTokens` list. The fee payer is configured on the server, as in mppx: a local `FeePayerSigner`/`FeePayerPrivateKey`, or a hosted service with `FeePayerURL` or `HostedFeePayer{URL, Headers}` (co-signs with `eth_fillTransaction`; the server recovers the sponsor, simulates and broadcasts). With one, every route is sponsored unless `ChargeParams.DisableFeePayer`; without one, sponsorship is never advertised (relays excepted). A sponsored charge is paid only with a transaction credential (req-tempo-charge-031): `validateHash` refuses hash credentials when `methodDetails.feePayer` is true, a push-only route never advertises sponsorship, a sponsored route keeps its configured `supportedModes` as in mppx (a zone credential is a push payment and uses no fee payer, so it may pay a sponsored charge), and the client refuses to push for a sponsored challenge (`CanHandleChallenge` skips one it would push, and keeps one it pays from its Zone). Challenges never carry a fee payer URL. `PrepareBroadcast` (mppx's `prepareBroadcast`) receives a transaction credential's exact final bytes beside the final simulation, before broadcast, and its error, panic or exit fails the payment; `SimulateBeforeBroadcast` false skips the pre-broadcast simulations of payer-funded transactions (sponsored ones and `Validate` always simulate). Both are refused with a Relay or a prebuilt `Config.Intent`. A reverted receipt for the final transaction this server broadcast fails with `Details["revertedTransaction"]` set to its hash. Zero-amount charges accept only proof credentials. The primary transfer carries `methodDetails.memo` (`ChargeParams.Memo`) exactly when set; push (hash) credentials must always carry the Challenge's attribution memo (a hash names no signer, so the memo binds it), and so must unsponsored pull (transaction) credentials on a route without `methodDetails.memo`, on some transfer (anyone holding the signed transaction can submit it), unless this server already broadcast that transaction for the Challenge; sponsored pull credentials may carry it, another memo or none. A pull credential answering a Challenge with a body digest must carry its attribution memo (only the transaction binds the body), as in mppx: a `methodDetails.memo` other than that attribution memo is refused (`serverMemoUnbound`), so a route with `Memo` that receives a body accepts no pull credential, except a retry of a transaction this server already broadcast for the Challenge (sponsored or not), or a sponsored one already settled (answered as a replay). No credential may carry an attribution memo for another realm or Challenge (that realm could accept the same transfer as a push credential). A configured memo is shared by every payer on the route and binds nothing, so a route with `methodDetails.memo` never offers or accepts push mode: `BuildChargeRequest` drops push from its `supportedModes` (empty becomes pull only, push-only is a configuration error) and `validateHash` refuses hash credentials for it with verification-failed. A configured memo that is the realm's attribution memo for another Challenge never matches, so a challenge-bound replay key can expire safely. Before checking a pull credential's attribution memo and broadcasting it, the server looks up its transaction's receipt (`rejectIncludedTransaction`) and, as mppx does, fails verification for a receipt of another hash or a reverted one (with `Details["revertedTransaction"]`, whoever broadcast it), and rejects a successful one already on chain as a replay (invalid-challenge): another server or the payer may have broadcast and counted it, and replay records can expire or be per-server. The exception is a transaction this server broadcast itself: before sending, it writes a broadcast record to the replay Store (`recordBroadcast`: the broadcast hash to the Challenge ID, and for a sponsored transaction its sender-signed hash to the first broadcast hash), kept after a failed settlement (receipt timeout, replay store write error, payment-outcome-unknown, including a first send answered as a duplicate for a sponsored or challenge-bound transaction, which may be this server's own send resent) and removed once it settles or the node refuses it. A first send of an unsponsored transaction that is not challenge-bound answered as a duplicate was submitted by someone else: its record is removed and it fails verification, never answered with an unknown outcome. A retry of the same Challenge's credential whose transaction landed settles from its receipt, still claiming the replay key atomically so it settles once.
- Stores (`pkg/store`, mppx's `Store` module, matched as exactly as Go allows; one interface every payment method shares, so Stripe and later methods never import `pkg/tempo`): base `store.Store` is only mppx's methods: Get, `Put(ctx, key, value, ...store.PutOptions)` (mppx's `put(key, value, { ttlMs })`: `PutOptions{TTL: d}`; zero or no options never expires, a negative TTL or more than one `PutOptions` is an error, reads return missing after expiry, a later Put/Update replaces value and expiry; implementations resolve options with `store.PutExpiry`) and Delete; there is no PutIfAbsent, PutIfAbsentUntil or ExpiringStore (a test checks the method sets). `AtomicStore`, whose `Update(ctx, key, fn) (any, error)` is mppx's `AtomicStore.update`: `fn` gets the current value (`ok` false when missing or expired) and returns a `Change` (`Op`: `ChangeNoop`, `ChangeSet` with `Value`, `ChangeDelete`; and `Result`, which Update returns once the change commits; the zero value is a noop) or an error that aborts without writing; `store.Update[R]` returns the result typed; `fn` may run more than once, so it must be side-effect free and never call the store. `Claimer` (`TryClaim`) and `ClaimReleaser` (`ReleaseClaim`) are mppx's optional `tryClaim`/`releaseClaim` fast paths. `store.TryClaim(ctx, s, key, expires, owner...)` and `store.ReleaseClaim(ctx, s, key, owner)` are mppx's helpers: the owner is optional (absent vs present, any string including ""; more than one is an error), the claim is mppx's `ReplayMarker` JSON (`{"expires":<ms, rounded up>,"owner":…,"type":"mppx:replay"}`, owner only when given), the store's `TryClaim` is used when it has one and otherwise `Update` (`store.ClaimUpdate`; a lapsed marker counts as unclaimed), an owned claim on a store with `TryClaim` but no `ReleaseClaim` is `ErrOwnedClaimUnsupported`, and release deletes only a marker with the same owner. `MemoryStore` holds its lock across `fn` and, as mppx's memory store, drops a `ReplayMarker` at its own expiry; `redisstore` (a GET script, then a Lua compare-and-swap, both on the key's primary; cluster-safe, one key; `Put` with a TTL is `SET PX`, `TryClaim` is a plain `SET NX PXAT` (Redis 6.2+), or `SET NX` with no Redis expiry for a claim until `expiring.Never`, with the compare-and-swap fallback; `Update` and that fallback need EVAL/EVALSHA, the claim of an unused key doesn't) and `sqlstore` (a read of value and expires, then one compare-and-swap UPDATE/DELETE matching both, or TryClaim's INSERT for a missing key; no transaction; the `expires` column holds a TTL or mirrors a `ReplayMarker`'s expiry as mppx's `expiresOf`, so `TryClaim` is one INSERT … ON CONFLICT statement; `Options.MaxAttempts`) retry with mppx's jittered backoff (`pkg/internal/storecas`) and fail with a `*store.UpdateConflictError` (mppx's message, `<label> update of "<key>" conflicted <n> times.`, labels `Redis store` and `SQL store`) after `DefaultUpdateMaxAttempts` (32). `ChangeSet` writes as `Put` without a TTL does: the value never expires. As in mppx, redisstore and sqlstore keep a TTL value's expiry with it in mppx's `mppx:expiring` record (`internal/expiring`, mppx's `src/internal/expiring.ts`: `{"expires":<ms>,"type":"mppx:expiring","value":<value as JSON>}`; a value that is not JSON is stored as is) besides Redis `PX` or the SQL `expires` column, escape a value of that shape put without a TTL or set by `Update` in a record that never expires (`expires` 8640000000000000), and unwrap records on every read (Get and `Update`'s `fn`), so values written before records existed read unchanged; TryClaim also replaces such a record past its own expiry that has no backend expiry (Redis through its compare-and-swap fallback, SQL with a second compare-and-swap UPDATE), since it reads as missing. The Tempo charge's settled-Receipt record keeps its own expiry, so it is put with `expiring.WithOwnExpiry` on the context (mppx's `ownExpiry`): redisstore and sqlstore set only the backend expiry and store it unwrapped, so servers that predate records still read it. `redisstore.New(client)` takes no default TTL (mppx's `Store.redis` has none). `pkg/tempo`'s `Store`, `AtomicStore` and `MemoryStore` are aliases of these, and `tempo.NewMemoryStore` returns `store.NewMemoryStore()`. Every implementation runs the contract in `internal/storetest` (`storetest.Run`: base, expiry, Update results and concurrent updates that must lose no write, claims with concurrent first claims that must have one winner, lapsed and mppx-written markers, optional and empty owners; `storetest.RunLegacyClaims`: replay keys earlier releases wrote with PutIfAbsent, raw and never expiring, or PutIfAbsentUntil, raw with a backend expiry, keep refusing claims until that expiry or forever); sqlstore's tests also run on Postgres with `MPP_TEST_POSTGRES_DSN`, and redisstore's contract on a real Redis with `MPP_TEST_REDIS_ADDR` (it flushes that database). The Tempo charge verifier's `Config.Store` and `IntentConfig.Store` stay typed `tempo.Store` (so callers holding one, such as the mpp-tools conformance adapter, still compile) but must implement `tempo.AtomicStore` (`NewIntent` refuses one without `Update`); the verifier, as mppx's charge server, claims replay keys with `store.TryClaim` (the claims of a transaction settlement owned by a random per-attempt owner and released with `store.ReleaseClaim` when it fails; `New` refuses a store with `TryClaim` but no `ReleaseClaim`), until the challenge's expiry plus grace with `ExpireReplayKeys` for challenge-bound credentials and otherwise until mppx's largest expiry (8.64e15 ms, `expiring.Never`); broadcast records are written with `Update` (absent only, the raw challenge ID as before) and, with `ExpireReplayKeys`, given a TTL with `Put`. Any value at a replay key that is not a lapsed `ReplayMarker` or an expired `mppx:expiring` record counts as used (`rejectUsedCredential`, `ClaimUpdate`, the Redis `NX` and SQL `ON CONFLICT` claims), so keys written by released versions keep blocking; `legacy_replay_test.go` seeds them. `TakeSettledPayment` also claims the settled record's `:used` key, which earlier releases claimed with PutIfAbsent before deleting the record, so a payment is recovered once while such a release shares the Store.
- Tempo client: a paid charge (amount above zero) is paid only when its `currency` is a TIP-20 token address (`0x20c0` followed by ten zero bytes, `isTIP20Address`), as the charge spec requires: the payment calls that address, at the payer's gas cost unless sponsored, and only a TIP-20 precompile's transfer cost is fixed by the protocol. `createCredential` refuses any other with `errNonTIP20Currency` before the payment policy or any RPC, and `CanHandleChallenge` skips it. Zero-amount proofs call nothing and are not checked.
- Tempo client: build `Config.PaymentPolicy` from `charge.MaxAmount`, `MaxAtomicAmount` and `AllowChainIDs` combined with `AllPolicies` (a rejection that wraps `ErrPaymentPolicy` is returned as is; any other is prefixed with its text, so the prefix appears once); trust proof realms with `Config.TrustedProofRealms`. Use `tempo.ChainIDMainnet`/`ChainIDModerato`, `tempo.USDCEAddress` and `tempo.RPCURLForChain` (which reports unknown chains). RPC clients built from URLs are cached per method (`pkg/tempo/internal/rpccache`).
- Zone payments (mppx's `zones` and `zone`): a server accepts withdrawals from Zones with `Config.Zones` or `ChargeParams.Zones` (`methodDetails.zones`) and verifies a `zone` credential against the Zone portal's `WithdrawalProcessed` event and `processWithdrawals` calldata on Tempo, claiming `tempo.ChargeZoneWithdrawalStoreKey`. A client pays from a Zone with `Config.Zone`; a failed settlement wait returns `*charge.ZoneSettlementPendingError` and a withdrawal with no receipt `*charge.ZoneWithdrawalUnknownError`, both carrying the `Challenge`; a receipt without the outbox's `WithdrawalRequested` log (a Zone RPC that redacts it) derives the candidate sender tags from `lastFallbackNonce` (`zone.SenderTagCandidates`), which `ZoneSettlementPendingError.SenderTags` lists; passing it to the same `Method`'s `CreateCredential` resumes without withdrawing again. Pending withdrawals are keyed by challenge and by its terms (JCS of zone, realm, method, intent, request, digest and opaque metadata without `pkg/internal/challengemeta.ReservedKeys`: `_mppx_nonce`, `_mpp_nonce` and `_mppx_expiry_grace`, which the server's `applicationMeta` strips too), so a new challenge for the same terms resumes only from the HTTP(S) origin that issued the first (`pkg/internal/paymentctx` carries the Transport's request origin; MCP has none, and other schemes never match) and otherwise fails closed. Past expiry plus `zone.RedemptionGrace`, a fresh challenge fails closed; retrying the original challenge only reconciles the existing receipt and settlement, never sends another withdrawal, and reports expiry after confirmed settlement. A credential produced after its challenge expired is reused only for that challenge. Expiry does not prove a withdrawal failed or that the merchant accepted it, so an unresolved withdrawal, one whose credential went out late and one that settled after its redemption window keep blocking challenges with the same terms, even after the window, until the caller reconciles it by hand and calls `Method.ResetZoneWithdrawal` with the original Challenge and its transaction hash (`ZoneSettlementPendingError.TransactionHash`, `ZoneWithdrawalUnknownError.TransactionHash` or `Method.ZoneWithdrawalTransactionHash`); errors for another or unverified origin omit the hash and sender tags. While such a withdrawal is unresolved, a challenge with other terms (such as another amount) to the same recipient address also fails with `ZoneSettlementPendingError` naming the earlier Challenge, as in mpp-rs, unless it comes from another known HTTP(S) origin, the earlier withdrawal was never sent or its credential went out late, or another call still waits on it within its redemption window; A retry the Zone cannot pay (pull only, without the Zone, with splits or a memo) on the Zone's parent chain is held back the same way instead of being paid on Tempo. `ResumesPayment`, `AddsFee` and `CanHandleChallenge` run before the call's origin is known, so they count only a withdrawal with no origin; a held-back challenge resumes nothing (`ResumesPayment` is false), so one the Zone would pay leaves the spending approval, with the fee, to the method (`AddsFee`), and any other is approved while the Transport selects an offer, where a refusal fails the request rather than paying a later offer. The Transport and MCP client retry `paymentctx.ErrSettlementPending` for the same challenge up to their retry limit. Servers accept an expired `hash` or `zone` credential only within `CredentialGrace` (an `ExpiryGraceIntent`), only for a challenge carrying the HMAC-bound `_mppx_expiry_grace` marker (set at issuance for a `server.ExpiryGraceIssuer`; issued as `2`, and a `hash` credential needs `2` while a `zone` credential also takes an earlier release's `1`), and only for a block from before the expiry; with `ExpireReplayKeys`, transaction hash claims for a challenge marked `2` last through `MaxCredentialGrace`; `CredentialGrace` with a Relay is rejected; hash credentials skip transfers from a Zone portal (`zone.IsPortalAddress`). `PaymentPolicy` sees the amount plus the withdrawal fee, `Zone.MaxWithdrawalFee` caps the fee, and the Transport never pays again after a 402 to a `zone` credential, as for `hash`: when it sent the push credential and the 402 offers a new Challenge, it returns a `*client.PaymentOutcomeUnknownError` whose `TransactionHash` names the payment, as mppx does. Zone IDs, portals, sender tags and the Zone ABIs are in `pkg/tempo/internal/zone`.

## Testing

The live tests are a nested module, `tests/` (`github.com/tempoxyz/mpp-go/tests`, with `replace` to the library), so testcontainers-go stays out of the library's `go.mod`. They use the `integration` build tag:

```bash
cd tests && go test -race -tags integration ./...                    # Docker only
TEMPO_RPC_URL=http://localhost:8545 go test -tags integration ./...  # running node (compose, Moderato)
```

- Without `TEMPO_RPC_URL`, `TestMain` starts the base Tempo test container, `tests/tempotest` (`Start`, or `Run(tb)` in one test): a thin wrapper over the Tempo team's published `ghcr.io/tempoxyz/tempo-localnet` image (see [tempoxyz/tempo docs/localnet.md](https://github.com/tempoxyz/tempo/blob/main/docs/localnet.md)), run with the image and command of the `tempo-node` service in `docker-compose.yml` (the single source of truth for the pinned digest; `TEMPO_LOCALNET_IMAGE` overrides it), on a loopback port, terminated at the end. It funds one shared payer once; tests using it run sequentially.
- The image's Docker `HEALTHCHECK` reports healthy only after the localnet's setup completes, so `tempotest.Start` waits for it (`wait.ForHealthCheck`) and `docker compose up -d --wait` does too.
- Then check a node with `internal/localnet.WaitReady` (the examples' `devnet.WaitForRPC`, `tempotest.Start` and `TestMain` for a `TEMPO_RPC_URL` node do), not `eth_chainId` alone: a fresh localnet answers RPC while its latest block is genesis, at timestamp 0, and rejects the faucet's and clients' expiring-nonce transactions (`valid_before ... too far in the future`) until it builds a block at the current time. `WaitReady` requires the latest block within 10s of the clock.
- They cover the HTTP charge flows, each framework adapter (net/http, chi, gin, echo, fiber), a paid MCP tool call, `redisstore.Store` replay protection against a real Redis container, and the examples: `examples/*/smoke_test.go` (also tagged `integration`) run each example's server and client, driven by `TestIntegrationExamples` as a child `go test ./examples/...`.
- `tests/redisstore` and `tests/sqlstore` hold the `redisstore` and `sqlstore` tests that need miniredis or the SQLite and Postgres drivers, so the library's `go.mod` does not require them. They have no build tag and need nothing external (set `MPP_TEST_POSTGRES_DSN` to also run on Postgres, `MPP_TEST_REDIS_ADDR` on a Redis server the test may flush): `cd tests && go test -race ./redisstore/... ./sqlstore/...`. CI runs them on both Go versions of the Test job with `-shuffle=on`, and lints them in the Lint job.
- `.github/workflows/smoke-cross-sdk.yml` pays the Go example server with the pinned mppx CLI and a small mppx server (`.github/smoke-cross-sdk/`) with the Go client.

<!-- BEGIN MPP SHARED: synced from tempoxyz/mpp-tools agents/shared.md. Edit it there; changes here are overwritten. -->

## MPP

Conventions every MPP repository shares, pulled together from their AGENTS.md files. Synced from [`agents/shared.md`](https://github.com/tempoxyz/mpp-tools/blob/main/agents/shared.md) in tempoxyz/mpp-tools: edit it there. The sections above it are this repository's own and win where they are more specific.

### This file

- Keep it to `# <repository>` and a short paragraph, then `## Commands`, `## Layout`, `## Conventions`, then only the sections this repository needs, then this section.
- Write rules an agent can act on: commands, paths, constraints. Leave out background, history and anything the code, specs or README already say.
- When you learn a convention the hard way, add it to the section it belongs to in the same pull request.

### Code

- Make the smallest change that does the job and follow the surrounding code. Start concrete; extract an abstraction only once several real uses share it.
- Keep the public API narrow. Add rather than remove or rename, and mark what you replace as deprecated before deleting it.
- Document every exported item (JSDoc, rustdoc, docstrings, Go doc comments). Comments say why, not what.
- Match mppx, the reference SDK: its names (Challenge, Credential, Receipt, Method), defaults, errors and behavior, unless the language forces otherwise; say why when it does.
- The IETF drafts in tempoxyz/mpp-specs (paymentauth.org) are the source of truth for the protocol, and mppx settles what they leave open. Link them instead of restating them.
- Add no dependency without a reason the pull request states. Prefer the standard library and what the repository already uses.
- Never log or commit keys, credentials, signatures, authorization headers or raw upstream errors.
- Tempo chain IDs: mainnet `4217`, Moderato testnet `42431`. Never `98865`.

### Tooling

Use each language's standard toolchain, run through the commands in `## Commands`, and keep it clean with warnings as errors:

- TypeScript: pnpm, strict `tsc`, ESM with `.js` relative imports, the repository's configured formatter and linter, Vitest.
- Python: uv, ruff (format and lint), a strict type checker (pyright or ty), pytest or unittest.
- Rust: cargo, `cargo fmt`, `cargo clippy -D warnings`, `cargo test`.
- Go: `gofmt`, `go vet`, golangci-lint, `go test -race`.
- Swift: SwiftPM, `swift test -Xswiftc -warnings-as-errors`.
- Run the checks that cover your change before opening a pull request, and add tests for behavior that matters, next to the existing ones.
- Pin GitHub Actions by full commit SHA. Workflows start with `tempoxyz/gh-actions/actions/secure-runner` and get write tokens from GitHub STS policies in `.github/sts/`, never stored secrets.

### Changes

- Commits and pull request titles use Conventional Commits: `feat:`, `fix:`, `docs:`, `refactor:`, `test:`, `chore:`, optionally scoped.
- Never edit `CHANGELOG.md` by hand. Record a release note the way `## Conventions` says (changeset, `.changelog/` fragment, or none when a workflow writes it).
- Keep changelog entries concise and in the past tense: at most two sentences on what changed for users. Leave design details and edge cases to the pull request.
- Before 1.0, bump `patch` for everything except a breaking public API change, which is `minor`.
- Don't edit README files unless asked.
- Never force-push.

### Docs and prose

- Active voice, present tense, second person. Sentence-case headings. No filler (just, simply, easily) and no Latin abbreviations.
- Capitalize Challenge, Credential and Receipt as MPP concepts. Say stablecoins, not crypto, and USDC.e for bridged USDC on Tempo. Write `mppx` in lowercase.

<!-- END MPP SHARED -->
