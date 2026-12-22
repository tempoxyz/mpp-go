---
github.com/tempoxyz/mpp-go: patch
---

Stopped the MCP client from paying a new Challenge after a sent Credential received a payment-outcome-unknown answer. The call now returns a `*mcpclient.ReconciliationError` holding the sent Credential, as the HTTP Transport returns a `*client.PaymentOutcomeUnknownError`.
