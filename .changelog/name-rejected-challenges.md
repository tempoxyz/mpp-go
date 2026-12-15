---
github.com/tempoxyz/mpp-go: patch
---

When the HTTP Transport refuses every offered Challenge before paying (spending limits or origin checks), it now returns `*client.ChallengesRejectedError`, whose message names each refused Challenge and why, for example `Rejected: tempo.charge: currency 0x20C0… on eip155:42431 is not one of the client's currencies: 0x20c0…74BE on eip155:42431`. It unwraps to each refusal, so `errors.Is(err, client.ErrPaymentLimitExceeded)` still matches. `*PaymentLimitExceededError` messages now name the refused currency, network or amount. Server-provided values are sanitized and truncated. The README quick start now uses the same server and client programs as the mpp.dev Go quickstart and runs `go mod tidy` before `go run .`.
