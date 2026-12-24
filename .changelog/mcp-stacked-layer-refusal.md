---
github.com/tempoxyz/mpp-go: patch
---

MCP client: errors returned by an inner payment layer (a decline, an origin
refusal, or a no-compatible-method error) no longer expose the server's
\*jsonrpc.Error to errors.As, so an outer Middleware layer installed on the same
mcp.Client does not treat the inner layer's refusal as a fresh payment-required
answer and retry with its own methods. Callers still match the inner layer's
error with errors.Is (e.g. ErrPaymentDeclined, ErrNoMethodFound).

As a consequence, IsPaymentRequiredError now returns false for errors that a
payment layer itself produced, where it previously returned true. This matches
the intended semantics: a payment layer's refusal is a final decision, not a
server answer that another layer should retry.
