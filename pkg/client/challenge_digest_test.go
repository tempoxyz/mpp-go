package client

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/internal/mpptest"
	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// digestChallenge returns a tempo/charge Challenge whose digest is digest.
func digestChallenge(t *testing.T, id, digest string) string {
	t.Helper()
	var opts []mpp.ChallengeOption
	if digest != "" {
		opts = append(opts, mpp.WithDigest(digest))
	}
	c := mpptest.NewChallenge("digest-test-secret-key-at-least-32-bytes", "example.test", "tempo", "charge",
		map[string]any{"amount": "1000", "currency": "USD", "recipient": id}, opts...)
	header, err := mpp.FormatChallenge(c)
	require.NoError(t, err)
	return header
}

// digestServer answers an unpaid request with challenges and a paid one with
// 200, counting the requests it receives.
func digestServer(calls *int, challenges ...string) roundTripFunc {
	return func(r *http.Request) (*http.Response, error) {
		*calls++
		if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
		}
		header := http.Header{}
		if r.Header.Get(mpp.HeaderAuthorization) != "" {
			return &http.Response{StatusCode: http.StatusOK, Header: header, Body: http.NoBody, Request: r}, nil
		}
		for _, challenge := range challenges {
			header.Add(mpp.HeaderWWWAuthenticate, challenge)
		}
		return &http.Response{StatusCode: http.StatusPaymentRequired, Header: header, Body: http.NoBody, Request: r}, nil
	}
}

// A Challenge that binds the digest of another body was issued for another
// request: the Transport refuses it before any approval or Credential, and
// pays a later offer that matches.
func TestTransport_ChallengeDigestMustMatchRequestBody(t *testing.T) {
	body := `{"op":"read"}`
	sum := sha256.Sum256([]byte(body))
	legacy := "sha-256=" + base64.StdEncoding.EncodeToString(sum[:])
	for _, test := range []struct {
		name       string
		method     string
		body       string
		challenges []string
		wantPaid   bool
		// wantRecipient is the recipient of the offer paid.
		wantRecipient string
	}{
		{"matching digest", http.MethodPost, body, []string{digestChallenge(t, "a", mpp.ComputeBodyDigest([]byte(body)))}, true, "a"},
		{"matching digest without colons", http.MethodPost, body, []string{digestChallenge(t, "a", legacy)}, true, "a"},
		{"no digest", http.MethodPost, body, []string{digestChallenge(t, "a", "")}, true, "a"},
		{"empty body", http.MethodGet, "", []string{digestChallenge(t, "a", mpp.ComputeBodyDigest(nil))}, true, "a"},
		{"digest of another body", http.MethodPost, body, []string{digestChallenge(t, "a", mpp.ComputeBodyDigest([]byte(`{"op":"delete"}`)))}, false, ""},
		{"digest of a body on a request without one", http.MethodGet, "", []string{digestChallenge(t, "a", mpp.ComputeBodyDigest([]byte(body)))}, false, ""},
		{"another body, then a matching offer", http.MethodPost, body, []string{
			digestChallenge(t, "a", mpp.ComputeBodyDigest([]byte(`{"op":"delete"}`))),
			digestChallenge(t, "b", mpp.ComputeBodyDigest([]byte(body))),
		}, true, "b"},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			method := &spendingTestMethod{intent: "charge"}
			var approved []string
			transport, err := NewHTTPTransport([]Method{method}, digestServer(&calls, test.challenges...),
				WithAuthorize(func(_ context.Context, requirement Requirement, _ *mpp.Challenge) error {
					approved = append(approved, requirement.Recipient)
					return nil
				}))
			require.NoError(t, err)
			var reqBody io.Reader
			if test.body != "" {
				reqBody = strings.NewReader(test.body)
			}
			req, err := http.NewRequest(test.method, "https://example.test/paid", reqBody)
			require.NoError(t, err)
			resp, err := transport.RoundTrip(req)
			if !test.wantPaid {
				var rejected *ChallengesRejectedError
				require.ErrorAs(t, err, &rejected)
				assert.ErrorIs(t, err, errChallengeDigestMismatch)
				assert.Zero(t, method.calls, "a Credential was created")
				assert.Empty(t, approved, "the offer was approved")
				assert.Equal(t, 1, calls)
				return
			}
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, 1, method.calls)
			assert.Equal(t, []string{test.wantRecipient}, approved)
			assert.Equal(t, 2, calls)
		})
	}
}

// The body is read and hashed once for all the offers of a 402 that bind a
// digest, however many there are.
func TestTransport_ChallengeDigestReadsBodyOnce(t *testing.T) {
	other := mpp.ComputeBodyDigest([]byte("other"))
	challenges := make([]string, 5)
	for i := range challenges {
		challenges[i] = digestChallenge(t, string(rune('a'+i)), other)
	}
	calls := 0
	transport, err := NewHTTPTransport([]Method{&spendingTestMethod{intent: "charge"}}, digestServer(&calls, challenges...))
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, "https://example.test/paid", strings.NewReader("body"))
	require.NoError(t, err)
	getBody := req.GetBody
	reads := 0
	req.GetBody = func() (io.ReadCloser, error) {
		reads++
		return getBody()
	}
	_, err = transport.RoundTrip(req)
	require.ErrorIs(t, err, errChallengeDigestMismatch)
	assert.Equal(t, 1, reads)
}

// A body that stalls while it is read for the digest check does not hold
// RoundTrip past the request's deadline.
func TestTransport_ChallengeDigestReadStopsWithContext(t *testing.T) {
	calls := 0
	transport, err := NewHTTPTransport([]Method{&spendingTestMethod{intent: "charge"}},
		digestServer(&calls, digestChallenge(t, "a", mpp.ComputeBodyDigest([]byte("body")))))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.test/paid", strings.NewReader("body"))
	require.NoError(t, err)
	req.GetBody = func() (io.ReadCloser, error) {
		stalled, _ := io.Pipe()
		return stalled, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := transport.RoundTrip(req)
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("RoundTrip did not return after the request's deadline")
	}
}

// countingCloser counts the calls to Close of the reader it wraps.
type countingCloser struct {
	io.ReadCloser
	closes atomic.Int32
}

func (c *countingCloser) Close() error {
	c.closes.Add(1)
	return c.ReadCloser.Close()
}

func TestTransport_ChallengeDigestReadClosesBodyOnce(t *testing.T) {
	calls := 0
	transport, err := NewHTTPTransport([]Method{&spendingTestMethod{intent: "charge"}},
		digestServer(&calls, digestChallenge(t, "a", mpp.ComputeBodyDigest([]byte("body")))))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.test/paid", strings.NewReader("body"))
	require.NoError(t, err)
	var replay *countingCloser
	req.GetBody = func() (io.ReadCloser, error) {
		stalled, _ := io.Pipe()
		replay = &countingCloser{ReadCloser: stalled}
		return replay, nil
	}
	_, err = transport.RoundTrip(req)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotNil(t, replay)
	assert.Equal(t, int32(1), replay.closes.Load())
}
