---
github.com/tempoxyz/mpp-go: patch
---

Add typed amounts and addresses at the request boundary; the wire format stays strings. `mpp.Amount` holds atomic base units parsed once from ASCII digits (`mpp.ParseAtomic`, `mpp.ParseDecimal`, `mpp.NewAmount`) into a big integer, optionally with its decimals, and converts to another unit scale only explicitly with `FloorToDecimals`, which rounds down (14999 base units at 6 decimals is 1 cent). `tempo.Address` is a validated address that compares case-insensitively and prints checksummed. `tempo.ChargeRequest.Terms` and `Transfers` return a request's amount, currency, recipient and splits as these types. The Tempo charge server and client and the Stripe charge now use them instead of per-call string and `big.Int` conversions, and the duplicate decimal and atomic parsers in the Tempo client policy, Stripe request parser, spending limits and proof check are gone. `mpp.ParseAmount` and the `ChargeRequest` string fields keep working.
