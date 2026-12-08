// Package chargeclient creates Stripe charge Credentials for MPP clients. It
// is usually imported as stripecharge alongside package client:
//
//	method, err := stripecharge.New(stripecharge.Config{
//		CreateToken: func(ctx context.Context, terms stripecharge.Terms) (string, error) {
//			return wallet.CreateSPT(ctx, terms.Amount, terms.Currency, terms.NetworkID, terms.ExpiresAt)
//		},
//	})
//	payer := client.New([]client.Method{method})
//
// Each Credential carries a Shared Payment Token (SPT) for the Challenge's
// terms. CreateToken usually calls the buyer's wallet or a server that holds
// the Stripe secret key needed to create one.
package chargeclient
