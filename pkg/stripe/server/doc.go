// Package chargeserver verifies Stripe charge Credentials and builds Stripe
// charge Challenges for MPP servers. It is usually imported as stripecharge
// alongside the generic HTTP 402 flow in package server:
//
//	method, err := stripecharge.New(stripecharge.Config{
//		Currency:  "usd",
//		Decimals:  2,
//		NetworkID: "profile_123",
//		SecretKey: os.Getenv("STRIPE_SECRET_KEY"),
//		Store:     shared, // such as a redisstore.Store
//	})
//	if err != nil {
//		return err
//	}
//	payments, err := server.New(method, "api.example.com", os.Getenv("MPP_SECRET_KEY"))
//
// Verify creates and confirms a Stripe PaymentIntent with the Credential's
// Shared Payment Token. The idempotency key binds the Challenge ID and the
// token, so Stripe replays its first response to a resent Credential instead
// of charging again, for as long as Stripe keeps the key (at least 24
// hours). Keep Challenge expiries shorter than that; the default is 5
// minutes.
//
// Config.Store records each Credential's charge. A charge whose outcome is
// unknown (no response from Stripe, a Stripe 5xx, or a PaymentIntent still
// processing) is answered with payment-outcome-unknown and Retry-After, and
// the same Credential sent again recovers Stripe's result and pays for its
// request once. It is required: share one Store across server instances.
package chargeserver
