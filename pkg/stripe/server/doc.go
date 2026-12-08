// Package chargeserver verifies Stripe charge Credentials and builds Stripe
// charge Challenges for MPP servers. It is usually imported as stripecharge
// alongside the generic HTTP 402 flow in package server:
//
//	method, err := stripecharge.New(stripecharge.Config{
//		Currency:  "usd",
//		Decimals:  2,
//		NetworkID: "profile_123",
//		SecretKey: os.Getenv("STRIPE_SECRET_KEY"),
//	})
//	payments := server.New(method, "api.example.com", os.Getenv("MPP_SECRET_KEY"))
//
// Verify creates and confirms a Stripe PaymentIntent with the Credential's
// Shared Payment Token. The idempotency key binds the Challenge ID and the
// token, so Stripe never charges one Credential twice.
package chargeserver
