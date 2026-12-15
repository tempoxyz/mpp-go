<br>
<br>

<p align="center">
  <a href="https://mpp.dev">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/tempoxyz/mpp/refs/heads/main/public/lockup-light.svg">
      <img alt="Machine Payments Protocol" src="https://raw.githubusercontent.com/tempoxyz/mpp/refs/heads/main/public/lockup-dark.svg" width="auto" height="120">
    </picture>
  </a>
</p>

<br>
<br>

# mpp-go

Go SDK for the [**Machine Payments Protocol**](https://mpp.dev)

[![Website](https://img.shields.io/badge/website-mpp.dev-black)](https://mpp.dev)
[![Docs](https://img.shields.io/badge/docs-mpp.dev-blue)](https://mpp.dev/sdk/go)
[![Go Reference](https://pkg.go.dev/badge/github.com/tempoxyz/mpp-go.svg)](https://pkg.go.dev/github.com/tempoxyz/mpp-go)
[![License](https://img.shields.io/badge/license-MIT%20OR%20Apache--2.0-blue)](LICENSE)

[MPP](https://mpp.dev) lets any client — agents, apps, or humans — pay for any service in the same HTTP request. It standardizes [HTTP 402](https://mpp.dev/protocol/http-402) with an open [IETF specification](https://paymentauth.org), so servers can charge and clients can pay without API keys, billing accounts, or checkout flows.
## Documentation

You can get started today by reading the [Go SDK docs](https://mpp.dev/sdk/go), the module-level [Go doc reference](https://pkg.go.dev/github.com/tempoxyz/mpp-go), exploring the [protocol overview](https://mpp.dev/protocol/), or jumping straight to the [quickstart](https://mpp.dev/quickstart/).

Package docs:

- [`pkg/client`](https://pkg.go.dev/github.com/tempoxyz/mpp-go/pkg/client)
- [`pkg/server`](https://pkg.go.dev/github.com/tempoxyz/mpp-go/pkg/server)
- [`pkg/tempo`](https://pkg.go.dev/github.com/tempoxyz/mpp-go/pkg/tempo)
- [`pkg/tempo/client`](https://pkg.go.dev/github.com/tempoxyz/mpp-go/pkg/tempo/client)
- [`pkg/tempo/server`](https://pkg.go.dev/github.com/tempoxyz/mpp-go/pkg/tempo/server)

## Install

Requires Go 1.26.12 or later.

In your Go module, install the package for the side you use (or both):

```bash
go get github.com/tempoxyz/mpp-go/pkg/tempo/client
go get github.com/tempoxyz/mpp-go/pkg/tempo/server
```

Install these packages rather than the module root: `go get github.com/tempoxyz/mpp-go` adds none of their dependencies, so the first build fails with missing `go.sum` entries until you run `go mod tidy`.

## Quick Start

### Get a testnet wallet

The examples run on the Moderato testnet (chain ID 42431). Create a key with [Foundry](https://getfoundry.sh)'s `cast`, then fund its address with test OUSD and pathUSD from the [Tempo faucet](https://tempo.com/developers/docs/quickstart/faucet):

```bash
cast wallet new
cast rpc tempo_fundAddress <address> --rpc-url https://rpc.moderato.tempo.xyz
```

The client signs with the private key (`MPP_PRIVATE_KEY`). The server needs only an address to receive payments (`Recipient`).

### Server

Set `MPP_SECRET_KEY`, which signs Challenges, to a random secret of at least 32 bytes:

```bash
export MPP_SECRET_KEY=$(openssl rand -hex 32)
```

```go
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"

	"github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
	charge "github.com/tempoxyz/mpp-go/pkg/tempo/server"
)

func main() {
	method, err := charge.New(charge.Config{
		// Development only; use a shared persistent Store in production.
		Store:     tempo.NewMemoryStore(),
		RPCURL:    "https://rpc.moderato.tempo.xyz",
		Recipient: "0x70997970c51812dc3a010c7d01b50e0d17dc79c8", // your address
	})
	if err != nil {
		log.Fatal(err)
	}

	payment, err := server.New(
		method,
		"api.example.com", // realm: your public host, the same on every replica
		os.Getenv("MPP_SECRET_KEY"),
	)
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("GET /paid", payment.ChargeFunc("0.50", func(w http.ResponseWriter, r *http.Request) {
		credential, receipt, _ := server.PaymentFromRequest(r)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":    "paid content",
			"payer":   credential.Source,
			"receipt": receipt.Reference,
		})
	}))

	log.Fatal(http.ListenAndServe(":8080", mux))
}
```

`payment.ChargeFunc(amount, handler)` charges a fixed price; use `server.ChargeMiddleware` with `server.ChargeParams` for a description, a per-route recipient or other options. In the handler, `server.PaymentFromRequest(r)` returns the Credential and Receipt. The realm is bound into every Challenge, so replicas that disagree on it reject each other's Challenges; `server.DetectRealm()` reads it from the environment. Internal payment errors, such as a route with no recipient, answer with a 500 that hides the cause and log it through `log/slog`.

If the endpoint already uses `Authorization` (API keys, Bearer tokens), create the server with `server.WithRequiresAuth(true)`. Challenges then advertise `header="Payment-Authorization"`, and clients send the Payment credential in that header instead of `Authorization`.

```go
payment, err := server.New(method, "api.example.com", secret, server.WithRequiresAuth(true))
if err != nil {
	log.Fatal(err)
}

handler := server.ChargeMiddleware(payment, server.ChargeParams{
	Amount:      "0.50",
	Description: "Paid content",
})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	_ = json.NewEncoder(w).Encode(map[string]any{"data": "paid content"})
}))
```

### Explicit replay storage

Local verifier construction requires an explicit `Store`, so an unconfigured
server cannot issue payable challenges. All
replicas must share persistent replay keys, with atomic `PutIfAbsent`, no eviction,
and fail-closed behavior on storage errors. `tempo.NewMemoryStore()` is an explicit
single-process development choice; it loses replay protection on restart. Existing
applications relying on the implicit memory store must configure storage. Relay
verification delegates replay protection to the relay.

### Client

Set `MPP_PRIVATE_KEY` to the funded testnet key. The example pays https://mpp.dev/api/ping/paid, a Moderato endpoint that charges 0.10 pathUSD; replace it with your paid endpoint.

```go
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/tempoxyz/mpp-go/pkg/client"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
	charge "github.com/tempoxyz/mpp-go/pkg/tempo/client"
)

func main() {
	method, err := charge.New(charge.Config{
		PrivateKey:    os.Getenv("MPP_PRIVATE_KEY"),
		RPCURL:        "https://rpc.moderato.tempo.xyz",
		PaymentPolicy: charge.MaxAmountAnyCurrency("0.50", 6), // at most 0.50 of any 6-decimal stablecoin per payment
	})
	if err != nil {
		log.Fatal(err)
	}

	c := client.New([]client.Method{method})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	response, err := c.Get(ctx, "https://mpp.dev/api/ping/paid")
	if err != nil {
		switch {
		case errors.Is(err, charge.ErrPaymentPolicy):
			log.Fatalf("payment declined: %v", err)
		case errors.Is(err, client.ErrNoMethodFound):
			log.Fatalf("no supported payment method: %v", err)
		case errors.Is(err, client.ErrHTTPSRequired):
			log.Fatal("use an HTTPS endpoint")
		default:
			log.Fatalf("request failed; check payment status before retrying: %v", err)
		}
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		log.Fatalf("unexpected HTTP status: %d", response.StatusCode)
	}
	receipt, err := mpp.ReceiptFromResponse(response)
	if err != nil {
		log.Fatalf("missing or invalid payment receipt: %v", err)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("paid with receipt %s: %s\n", receipt.Reference, body)
}
```

The limit is in display units. `charge.MaxAmountAnyCurrency` applies it to every currency, which suits the Tempo stablecoins (all 6 decimals) on testnet, where the ping endpoint charges pathUSD and the server above offers OUSD first. To pay one currency only, use `charge.MaxAmount(tempo.OUSDAddress, "0.50", 6)`; combine policies with `charge.AllPolicies` and `charge.AllowChainIDs`. The policy runs after the client picks a Challenge, so to skip offers in other currencies or above a limit while choosing among several, also pass `client.WithMaxPayment(client.AssetLimit{...})`, in base units, to `client.New`. For a standard `*http.Client`, use `charge.NewHTTPClient(config)`.

## Examples

| Example | Description |
|---------|-------------|
| [basic](./examples/basic/) | Separate-process demo with a long-running server and standalone client, mirroring the `mpp-rs` sample layout |
| [chi/server](./examples/chi/server/) | Chi router example using the existing `net/http` middleware helpers |
| [gin/server](./examples/gin/server/) | Gin example using the dedicated adapter package and context helpers |
| [echo/server](./examples/echo/server/) | Echo example using the dedicated adapter package and context helpers |
| [fiber/server](./examples/fiber/server/) | Fiber example using the dedicated adapter package and context helpers |
| [charge-basic](./examples/charge-basic/) | Generic Tempo charge flow using the high-level MPP client and server helpers, available in both one-command and separate-process layouts |
| [charge-hash](./examples/charge-hash/) | Push-mode charge flow with a hash credential, available in both one-command and separate-process layouts |
| [charge-fee-payer](./examples/charge-fee-payer/) | Sponsored Tempo charge flow where the server co-signs as a fee payer, available in both one-command and separate-process layouts |
| [charge-relay](./examples/charge-relay/) | Moderato charge flow that delegates credential validation and broadcast to Tempo API's MPP relay |

## Idempotent POST Charges

For paid POST routes or agent tool calls, bind each logical operation to a
stable `ExternalID`. The value is included in the MPP charge request and echoed
back in the `Payment-Receipt`, so servers can distinguish a safe retry from a
different paid operation. `ExternalID` is receipt metadata; it does not by
itself persist or reject duplicate operations. Your application must keep its
own idempotency record or response cache keyed by the client idempotency value
before running the paid side effect.

If your API already accepts an `Idempotency-Key` header, pass that value through
as `ChargeParams.ExternalID` when constructing the charge:

```go
externalID := r.Header.Get("Idempotency-Key")
if externalID == "" {
	http.Error(w, "missing Idempotency-Key", http.StatusBadRequest)
	return
}

result, err := payment.Charge(r.Context(), server.ChargeParams{
	Authorization: r.Header.Get("Authorization"),
	Amount:        "0.50",
	Description:   "Create report",
	ExternalID:    externalID,
})
```

Use the same `ExternalID` for retries of the same operation. Do not generate a
new value for each retry, and avoid reusing one value across different paid
operations. On retry, check the stored idempotency result first and return the
cached response or receipt instead of executing the POST operation again.

## Split Credential Lifecycle

Server intents can register separate advisory validation and settlement hooks:

```go
intent, err := server.NewIntent("charge", server.IntentHooks{
	Validate:  validateCredential,
	Broadcast: broadcastCredential,
})
```

The constructed intent satisfies the public `server.BroadcastingIntent`
interface as well as the backwards-compatible `server.Intent` interface. Custom
intents can implement `server.ValidatingIntent` or `server.BroadcastingIntent`
directly. Servers can run the phases independently:

```go
validation, err := payment.ValidateCredential(ctx, credential)
receipt, err := payment.BroadcastCredential(ctx, credential)
```

`ValidateCredential` requires a `server.ValidatingIntent` and must not consume
replay state, sign fee-payer transactions, or broadcast.
`BroadcastCredential` re-validates before settlement. `VerifyCredential`
remains an alias for the mutating broadcast path, and legacy intents that only
implement `Verify` continue to work for paid routes and broadcasts.

The built-in Tempo charge intent implements the split lifecycle locally. Tempo
relay methods implement the same lifecycle by delegating validation to `POST
/v1/mpp/validate` and finalization to `POST /v1/mpp/broadcast`.

## Web Frameworks

The most common Go HTTP stacks today are `net/http`, Gin, Echo, Chi, and Fiber.
MPP already integrates directly with `net/http`, which also covers Chi because
Chi handlers and middleware use the standard `http.Handler` interfaces.

For the most common non-stdlib frameworks, mpp-go ships first-class adapters:

- [`pkg/server/gin`](https://pkg.go.dev/github.com/tempoxyz/mpp-go/pkg/server/gin) for Gin
- [`pkg/server/echo`](https://pkg.go.dev/github.com/tempoxyz/mpp-go/pkg/server/echo) for Echo
- [`pkg/server/fiber`](https://pkg.go.dev/github.com/tempoxyz/mpp-go/pkg/server/fiber) for Fiber

Chi needs no special adapter:

```go
router.With(server.ChargeMiddleware(payment, server.ChargeParams{
	Amount:      "0.50",
	Description: "Paid content",
})).Get("/paid", func(w http.ResponseWriter, r *http.Request) {
	credential := server.CredentialFromContext(r.Context())
	receipt := server.ReceiptFromContext(r.Context())
	_ = json.NewEncoder(w).Encode(map[string]any{
		"payer":   credential.Source,
		"receipt": receipt.Reference,
	})
})
```

Gin route middleware:

```go
router.GET("/paid", ginadapter.ChargeMiddleware(payment, server.ChargeParams{
	Amount:      "0.50",
	Description: "Paid content",
}), func(c *gin.Context) {
	credential := ginadapter.Credential(c)
	receipt := ginadapter.Receipt(c)
	c.JSON(http.StatusOK, gin.H{
		"payer":   credential.Source,
		"receipt": receipt.Reference,
	})
})
```

Echo route middleware:

```go
e.GET("/paid", func(c *echo.Context) error {
	credential := echoadapter.Credential(c)
	receipt := echoadapter.Receipt(c)
	return c.JSON(http.StatusOK, map[string]any{
		"payer":   credential.Source,
		"receipt": receipt.Reference,
	})
}, echoadapter.ChargeMiddleware(payment, server.ChargeParams{
	Amount:      "0.50",
	Description: "Paid content",
}))
```

Fiber route middleware:

```go
app.Get("/paid", fiberadapter.ChargeMiddleware(payment, server.ChargeParams{
	Amount:      "0.50",
	Description: "Paid content",
}), func(c *fiber.Ctx) error {
	credential := fiberadapter.Credential(c)
	receipt := fiberadapter.Receipt(c)
	return c.Status(http.StatusOK).JSON(fiber.Map{
		"payer":   credential.Source,
		"receipt": receipt.Reference,
	})
})
```

## Protocol

Built on the ["Payment" HTTP Authentication Scheme](https://paymentauth.org), an open specification proposed to the IETF. See [mpp.dev/protocol](https://mpp.dev/protocol/) for the full protocol overview, or the [IETF specification](https://paymentauth.org) for the wire format.

## Contributing

```
git clone https://github.com/tempoxyz/mpp-go
cd mpp-go
go test ./...
```

## Security

See [`SECURITY.md`](./SECURITY.md) for reporting vulnerabilities.

## License

Licensed under either of [Apache License, Version 2.0](./LICENSE-APACHE) or [MIT License](./LICENSE-MIT) at your option.

Unless you explicitly state otherwise, any contribution intentionally submitted
for inclusion in this project by you, as defined in the Apache-2.0 license,
shall be dual licensed as above, without any additional terms or conditions.

### Payment request safety

Hash-mode clients validate the credential header size before broadcasting. For custom clients,
serialize with `mpp.FormatCredential(credential)` and handle its error.

Every server-issued Challenge carries a random `_mpp_nonce` (16 bytes,
base64url without padding) in its HMAC-bound opaque metadata by default, the
same key every MPP SDK uses, so identical charges never share a Challenge ID.
`_mpp_nonce` and the legacy `_mppx_nonce` are reserved; do not set either in
`ChargeParams.Meta`. Bind authenticated application context with
`ChargeParams{Meta: map[string]string{"account": authenticatedAccountID}}` when
a payment must authorize a specific caller. Derive this ID from trusted
session authentication, never directly from request input. Nonces prevent
challenge collisions; they do not make leaked complete credentials safe.
Low-level challenge constructors remain deterministic, so custom issuance must
supply its own unique, authenticated context.

Tempo charge accepts push (hash, Zone) and proof credentials only for a
Challenge whose opaque metadata carries `_mpp_nonce` (or the legacy
`_mppx_nonce`), and accepts pull (transaction) credentials either way, as
mppx does. `Mpp.Charge` and `VerifyOrChallenge` add the nonce. If you build
Tempo charge Challenges with `mpp.NewChallengeWithError`, add 16 random bytes,
base64url without padding, under `_mpp_nonce` with `mpp.WithMeta`, or offer
only pull mode; zero-amount charges, paid only with a proof, need the nonce.

Verification accepts Challenges with `_mpp_nonce`, with the legacy
`_mppx_nonce` that earlier mpp-go releases issued, and with no nonce, so
existing Challenges remain valid until their original expiry. Turn issuance off
with `server.WithChallengeNonce(false)` (or `VerifyParams.DisableChallengeNonce`
when calling `VerifyOrChallenge`); identical charges then share a Challenge ID.
