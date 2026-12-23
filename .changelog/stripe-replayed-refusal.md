---
github.com/tempoxyz/mpp-go: patch
---

Changed the Stripe charge server to answer a Credential whose refusal Stripe replays for an earlier request, such as a decline, as a replayed Credential (invalid-challenge, "Payment has already been processed") instead of a verification failure, as mppx does.

Changed the HTTP client Transport and the MCP client to create a new Credential when a 402 offers again the Challenge the last request answered, as mppx's clients do, instead of sending the rejected Credential again. A Credential is still sent again only after payment-expired, for a push Credential, or (over HTTP) for a paid HEAD request. A declined Stripe card paid through the client now ends as `stripe.card_declined` instead of a replayed Credential.
