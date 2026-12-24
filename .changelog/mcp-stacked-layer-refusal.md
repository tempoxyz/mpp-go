---
github.com/tempoxyz/mpp-go: patch
---

MCP client: when Middleware is installed twice on one mcp.Client, errors from
the inner payment layer (a decline, an origin refusal, or a no-compatible-method
error) no longer let the outer layer retry with its own methods. The inner
layer's refusal is treated as final before the outer layer checks for a
payment-required answer.

Single-layer behavior is unchanged: errors.As still finds *jsonrpc.Error, and
IsPaymentRequiredError returns the same result as before.
