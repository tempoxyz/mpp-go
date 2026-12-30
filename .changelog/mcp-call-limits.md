---
github.com/tempoxyz/mpp-go: patch
---

Add `MaxPayments` and `MaxResends` to the MCP client's `Config`, and `mcpclient.WithMaxPayments` and `mcpclient.WithMaxResends` to override them for one call, limiting how many new Credentials one tool call may create and how often it may send one again, as mppx's `McpClient` `maxPayments` and `maxResends`. A call over a limit ends with a `*client.PaymentLimitExceededError` whose `Reason` is `count`, with new `Credential` and `Cause` fields.
