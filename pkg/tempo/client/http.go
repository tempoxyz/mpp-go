package chargeclient

import (
	"net/http"

	mppclient "github.com/tempoxyz/mpp-go/pkg/client"
)

// NewHTTPClient returns a standard HTTP client that pays Tempo charge
// Challenges with config. Set Config.PaymentPolicy to authorize payments.
// Options apply to the HTTP client, not the Tempo RPC connection.
//
// As with [mppclient.NewHTTPClient], a timeout after sending a Credential
// may mask the payment outcome. Do not assume a timeout means no payment.
// Use [New] with [mppclient.New] for typed payment outcome errors.
func NewHTTPClient(config Config, opts ...mppclient.Option) (*http.Client, error) {
	method, err := New(config)
	if err != nil {
		return nil, err
	}
	return mppclient.NewHTTPClient([]mppclient.Method{method}, opts...)
}
