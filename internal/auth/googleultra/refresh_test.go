package googleultra

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestGoogleUltraRefreshRejectsUntrustedResponses(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := publicJWK(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := key.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	pub["d"] = urlEncoding.EncodeToString(raw)
	meta := map[string]any{"refresh_token": "fixture", "dpop": map[string]any{"jwk": pub}}
	date := time.Now().UTC().Add(2 * time.Minute).Truncate(time.Second)
	for _, tc := range []struct {
		code, attempts int
		reply          string
		terminal       bool
	}{
		{400, 2, `{"error":"invalid_dpop_proof"}`, false},
		{400, 2, `{"error":"use_dpop_nonce"}`, false},
		{400, 1, `{"error":"invalid_grant","error_description":"private-detail"}`, true},
		{503, 1, `{"error":"invalid_grant"}`, false},
		{307, 1, `{}`, false},
		{200, 1, `{"access_token":"other","scope":"other","expires_in":60}`, false},
	} {
		attempts := 0
		transport := syntheticTransport(
			func(req *http.Request) *http.Response {
				attempts++
				if req.URL.String() != tokenURL || attempts > tc.attempts {
					t.Fatal("unexpected retry or redirect")
				}
				if attempts == 2 && strings.Contains(tc.reply, "invalid_dpop_proof") {
					data, err := urlEncoding.DecodeString(strings.Split(req.Header.Get("DPoP"), ".")[1])
					var claims struct{ Iat int64 }
					if err != nil || json.Unmarshal(data, &claims) != nil || claims.Iat != date.Unix() {
						t.Fatal("proof timestamp did not use server time")
					}
				}
				res := syntheticResponse(tc.code, tc.reply)
				res.Header.Set("Date", date.Format(http.TimeFormat))
				res.Header.Set("DPoP-Nonce", "challenge")
				res.Header.Set("Location", "https://example.invalid/")
				return res
			},
		)
		updated, err := Refresh(t.Context(), syntheticConfig(), &http.Client{Transport: transport}, meta)
		var rejected grantError
		if err == nil || updated != nil || attempts != tc.attempts || errors.As(err, &rejected) != tc.terminal ||
			strings.Contains(err.Error(), "private-detail") {
			t.Fatalf("status %d, attempts %d, error %v", tc.code, attempts, err)
		}
	}
	pub["x"] = "changed"
	if _, err := deviceKey(meta["dpop"].(map[string]any)); !errors.Is(err, errDevice) {
		t.Fatal("inconsistent device key accepted")
	}
}
