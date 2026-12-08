package paymentreplay

import (
	"context"
	"testing"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

func TestApplies(t *testing.T) {
	nonce := map[string]string{"_mpp_nonce": "n"}
	legacy := map[string]string{"_mppx_nonce": "n"}
	cases := []struct {
		name   string
		method string
		echo   mpp.ChallengeEcho
		want   bool
	}{
		{"get", "GET", mpp.ChallengeEcho{Opaque: nonce}, true},
		{"head", "HEAD", mpp.ChallengeEcho{Opaque: legacy}, true},
		{"post without digest", "POST", mpp.ChallengeEcho{Opaque: nonce}, false},
		{"post with digest", "POST", mpp.ChallengeEcho{Opaque: nonce, Digest: "sha-256=:x:"}, true},
		{"no nonce", "GET", mpp.ChallengeEcho{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithRequest(context.Background(), Request{Method: tc.method, URL: "example.com/a"})
			if _, got := Applies(ctx, &tc.echo); got != tc.want {
				t.Fatalf("Applies() = %v, want %v", got, tc.want)
			}
		})
	}
	if _, ok := Applies(context.Background(), &mpp.ChallengeEcho{Opaque: nonce}); ok {
		t.Fatal("Applies() without a captured request = true")
	}
}

func TestDigestBindsMethodAndURL(t *testing.T) {
	a := Request{Method: "get", URL: "example.com/a"}.Digest()
	if a != (Request{Method: "GET", URL: "example.com/a"}).Digest() {
		t.Fatal("method case changes the digest")
	}
	if a == (Request{Method: "GET", URL: "example.com/b"}).Digest() || a == (Request{Method: "HEAD", URL: "example.com/a"}).Digest() {
		t.Fatal("digest ignores the method or URL")
	}
}
