package chargeserver

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
	mppserver "github.com/tempoxyz/mpp-go/pkg/server"
	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// captureDefaultLog sends slog's default logger to a buffer for the rest of
// the test. Tests that call it must not run in parallel.
func captureDefaultLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func TestNewWarnsWithoutRecipient(t *testing.T) {
	logs := captureDefaultLog(t)

	_, err := New(Config{Store: tempo.NewMemoryStore(), Recipient: testRecipient, ChainID: tempo.ChainIDModerato})
	require.NoError(t, err)
	assert.Empty(t, logs.String())

	_, err = New(Config{Store: tempo.NewMemoryStore(), ChainID: tempo.ChainIDModerato})
	require.NoError(t, err, "a route may still set ChargeParams.Recipient")
	assert.Contains(t, logs.String(), "level=WARN")
	assert.Contains(t, logs.String(), "Config.Recipient is empty")

	logs.Reset()
	_, err = New(Config{Relay: &RelayConfig{APIKey: "test-key"}, ChainID: tempo.ChainIDModerato})
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "Config.Recipient is empty")
}

// A method without a recipient answers routes that set none with a 500 and
// logs why, and still serves routes that set one.
func TestMissingRecipientIsLogged(t *testing.T) {
	logs := captureDefaultLog(t)

	method, err := New(Config{Store: tempo.NewMemoryStore(), ChainID: tempo.ChainIDModerato})
	require.NoError(t, err)
	payment, err := mppserver.New(method, "api.example.com", offersSecret)
	require.NoError(t, err)
	paid := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})

	rec := httptest.NewRecorder()
	payment.ChargeFunc("0.01", paid).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/fortune", nil))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Empty(t, rec.Header().Get(mpp.HeaderWWWAuthenticate))
	assert.NotContains(t, rec.Body.String(), "recipient")
	assert.Contains(t, logs.String(), "mpp: internal payment error")
	assert.Contains(t, logs.String(), "tempo server: recipient must be configured on the method or the request")

	rec = httptest.NewRecorder()
	mppserver.ChargeMiddleware(payment, mppserver.ChargeParams{Amount: "0.01", Recipient: testRecipient})(paid).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/fortune", nil))
	assert.Equal(t, http.StatusPaymentRequired, rec.Code)
	assert.NotEmpty(t, rec.Header().Get(mpp.HeaderWWWAuthenticate))
}
