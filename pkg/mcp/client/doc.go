// Package client pays for MCP tool calls made with the official MCP Go SDK
// (github.com/modelcontextprotocol/go-sdk), matching mppx's McpClient.wrap.
//
// Wrap installs sending middleware on an *mcp.Client, so every session it
// connects, and every CallTool on them, handles payment challenges whether
// they arrive as payment-required JSON-RPC errors (-32042 or -32043) or as
// tool results carrying _meta["org.paymentauth/payment-required"]. The
// client pays with a configured method and retries the call with the
// Credential in _meta["org.paymentauth/credential"]; Receipt reads the
// receipt from the result:
//
//	c := mcp.NewClient(&mcp.Implementation{Name: "my-client", Version: "1.0.0"}, nil)
//	mcpclient.Wrap(c, mcpclient.Config{Methods: []client.Method{method}})
//	session, err := c.Connect(ctx, transport, nil)
//	...
//	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "premium_tool"})
//	receipt, err := mcpclient.Receipt(result)
//
// A rejected hash payment has already been submitted, and a Credential
// answered with invalid-challenge or payment-expired may already have settled.
// Reconcile it before retrying the tool call; the error retains both its
// Credential and server cause:
//
// var reconciliation *mcpclient.ReconciliationError
//
//	if errors.As(err, &reconciliation) {
//	    // Check the Credential, or the transaction hash in the cause if confirmation failed before presentation.
//	    return err
//	}
//
// Config.MaxPayments and Config.MaxResends limit how many Credentials one tool
// call may create and how often it may send one again; WithMaxPayments and
// WithMaxResends override them for a call. A call over a limit ends with a
// *client.PaymentLimitExceededError whose Reason is "count", which holds the
// Credential sent last:
//
//	ctx = mcpclient.WithMaxPayments(ctx, 1)
//	ctx = mcpclient.WithMaxResends(ctx, 1)
//	result, err := session.CallTool(ctx, params)
//
// Middleware returns the same handling as sending middleware to install
// yourself, without Wrap's per-client registry:
//
//	c.AddSendingMiddleware(mcpclient.Middleware(mcpclient.Config{Methods: methods}))
//
// A zero-amount Tempo proof authenticates the payer at the challenge realm,
// so the client binds it to the session that received the challenge: it
// signs one only for a session connected with Connect (a Streamable HTTP
// transport whose HTTP client refuses cross-origin redirects) and whose endpoint origin the payment method trusts for that realm (by
// default an HTTPS endpoint on the default port whose hostname is the realm; the
// Tempo method's Config.TrustedProofRealms adds others by origin). A server
// cannot relay another server's challenge through a shared client:
//
//	session, err := mcpclient.Connect(ctx, c, &mcp.StreamableClientTransport{
//		Endpoint: "https://service.example/mcp",
//	}, nil)
//
// Sessions without an endpoint (stdio, in-memory) get proofs only when
// Config.ValidateTempoProofSession authorizes them. A Streamable HTTP session
// whose client follows cross-origin redirects (http.DefaultClient does) never
// gets one, since a redirect could deliver it to another server.
package client
