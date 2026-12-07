package fiberadapter

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	fiberfw "github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/server"
)

func TestChargeMiddlewareGivesIdentityTheRemoteAddress(t *testing.T) {
	t.Parallel()

	var seen atomic.Value
	verifier := &server.IdentityVerifier{Verify: func(r *http.Request) server.IdentityVerification {
		seen.Store(r.RemoteAddr)
		return server.IdentityVerification{Status: server.IdentityValid}
	}}
	payment := newTestServer(t, offersTestMethod{}, "api.example.com", "test-secret-key-minimum-32-byte-secret")
	var want string
	app := fiberfw.New()
	app.Use(func(c *fiberfw.Ctx) error {
		want = c.Context().RemoteAddr().String()
		return c.Next()
	})
	app.Get("/paid", ChargeMiddleware(payment, server.ChargeParams{Amount: "1", Identity: []*server.IdentityVerifier{verifier}}),
		func(c *fiberfw.Ctx) error { return c.SendString("ok") })

	response, err := app.Test(httptest.NewRequest(http.MethodGet, "/paid", nil))
	require.NoError(t, err)
	response.Body.Close()
	require.Equal(t, http.StatusPaymentRequired, response.StatusCode)
	require.NotEmpty(t, want)
	assert.Equal(t, want, seen.Load())
}
