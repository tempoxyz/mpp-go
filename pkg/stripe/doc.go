// Package stripe holds the Stripe charge method's shared types: its name, the
// request a Stripe charge Challenge carries, the Credential payload and
// Stripe's minimum charge amounts.
//
// A Stripe charge Credential carries a Shared Payment Token (SPT) that the
// buyer's agent creates for the Challenge's amount; the seller's server
// creates and confirms a Stripe PaymentIntent with it. Package
// github.com/tempoxyz/mpp-go/pkg/stripe/server verifies Credentials and
// package github.com/tempoxyz/mpp-go/pkg/stripe/client creates them.
//
// See https://paymentauth.org/draft-stripe-charge-00.html.
package stripe
