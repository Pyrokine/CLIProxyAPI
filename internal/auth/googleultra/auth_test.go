package googleultra

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	log "github.com/sirupsen/logrus"
	"golang.org/x/oauth2"
)

type syntheticTransport func(*http.Request) *http.Response

func (f syntheticTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

func syntheticResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

type closeErrorBody struct{ io.Reader }

func (closeErrorBody) Close() error { return errors.New("synthetic private detail") }

func TestGoogleUltraResponseCloseFailurePreservesResult(t *testing.T) {
	var output strings.Builder
	previous := log.StandardLogger().Out
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	client := &http.Client{
		Transport: syntheticTransport(
			func(*http.Request) *http.Response {
				body := closeErrorBody{strings.NewReader(`{"refresh_token":"rotated"}`)}
				return &http.Response{StatusCode: http.StatusOK, Body: body}
			},
		),
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tokenURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	var result tokenResponse
	status, _, err := requestJSON(client, req, &result)
	if err != nil || status != http.StatusOK || result.Refresh != "rotated" {
		t.Fatalf("lost valid OAuth result: status=%d err=%v", status, err)
	}
	if warning := output.String(); !strings.Contains(warning, "response body close failed") ||
		strings.Contains(warning, "private") {
		t.Fatal("missing or unsanitized OAuth close warning")
	}
}

func syntheticConfig() *config.Config {
	return &config.Config{
		GoogleUltra: config.GoogleUltraConfig{
			ClientID: "synthetic-app", ClientSecret: "synthetic-config", ClientVersion: "test/1",
		},
	}
}

func syntheticID(t *testing.T, signer *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	body, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	header := urlEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"fixture"}`))
	input := header + "." + urlEncoding.EncodeToString(body)
	hash := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, signer, crypto.SHA256, hash[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + urlEncoding.EncodeToString(sig)
}

func checkProof(t *testing.T, req *http.Request) (string, map[string]string) {
	t.Helper()
	decode := func(part string) []byte {
		b, err := urlEncoding.DecodeString(part)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	parts := strings.Split(req.Header.Get("DPoP"), ".")
	if len(parts) != 3 {
		t.Fatal("missing DPoP")
	}
	var header struct {
		Alg, Typ string
		Jwk      map[string]string
	}
	if json.Unmarshal(decode(parts[0]), &header) != nil || header.Typ != "dpop+jwt" || header.Alg != "ES256" ||
		header.Jwk["d"] != "" || len(header.Jwk) != 4 {
		t.Fatal("invalid public proof header")
	}
	point := append([]byte{4}, decode(header.Jwk["x"])...)
	point = append(point, decode(header.Jwk["y"])...)
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	sig := decode(parts[2])
	if len(sig) != 64 || !ecdsa.Verify(pub, hash[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("proof signature failed")
	}
	var claims map[string]any
	if json.Unmarshal(decode(parts[1]), &claims) != nil || claims["htu"] != tokenURL || claims["htm"] != "POST" {
		t.Fatal("unexpected proof target")
	}
	return parts[0], map[string]string{"nonce": fmt.Sprint(claims["nonce"]), "jti": fmt.Sprint(claims["jti"])}
}

func TestGoogleUltraConsentIdentityAndRotation(t *testing.T) {
	cfg := syntheticConfig()
	login, err := Begin(cfg, CallbackPort)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(login.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Host != "accounts.google.com" || u.Scheme != "https" || q.Get("client_id") != cfg.GoogleUltra.ClientID ||
		q.Get("code_challenge_method") != "S256" || q.Get("access_type") != "offline" ||
		!hasPlanScope(q.Get("scope")) ||
		q.Get("nonce") == "" || q.Get("nonce") == login.State || q.Get("state") != login.State ||
		q.Get("redirect_uri") != "http://127.0.0.1:8787/oauth2callback" ||
		strings.Contains(login.URL, login.verifier) ||
		strings.Contains(login.URL, cfg.GoogleUltra.ClientSecret) {
		t.Fatal("invalid authorization request")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{
		"iss": "https://accounts.google.com", "sub": "synthetic-subject", "aud": cfg.GoogleUltra.ClientID,
		"nonce": q.Get("nonce"), "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
	}
	const code = "synthetic-code"
	var refreshes int
	var public, previousJTI string
	login.client.Transport = syntheticTransport(
		func(r *http.Request) *http.Response {
			switch r.URL.String() {
			case keysURL:
				if r.Method != "GET" || r.Header.Get("DPoP") != "" || r.Header.Get("Authorization") != "" {
					t.Fatal("credential sent with public key lookup")
				}
				return syntheticResponse(
					200, fmt.Sprintf(
						`{"keys":[{"kid":"fixture","kty":"RSA","alg":"RS256","use":"sig","n":%q,"e":"AQAB"}]}`,
						urlEncoding.EncodeToString(key.N.Bytes()),
					),
				)
			case tokenURL:
				if err := r.ParseForm(); err != nil || r.Form.Get("client_secret") != cfg.GoogleUltra.ClientSecret {
					t.Fatal("missing explicit client configuration")
				}
				header, proof := checkProof(t, r)
				if r.Form.Get("grant_type") == "authorization_code" {
					public = header
					if r.Form.Get("code") != code || proof["jti"] != digest(code) ||
						oauth2.S256ChallengeFromVerifier(r.Form.Get("code_verifier")) != q.Get("code_challenge") {
						t.Fatal("grant not bound to callback and verifier")
					}
					res := syntheticResponse(
						200, fmt.Sprintf(
							`{"access_token":"first","refresh_token":"initial",`+
								`"scope":%q,"expires_in":3600,"id_token":%q}`, planScope, syntheticID(t, key, claims),
						),
					)
					res.Header.Set("DPoP-Nonce", "exchange-only")
					return res
				}
				refreshes++
				if public != header || r.Form.Get("refresh_token") != "initial" || proof["jti"] == previousJTI {
					t.Fatal("refresh lost its binding or reused proof")
				}
				previousJTI = proof["jti"]
				if refreshes == 1 {
					if proof["nonce"] != "<nil>" {
						t.Fatal("sign-in nonce reused")
					}
					res := syntheticResponse(400, `{"error":"use_dpop_nonce"}`)
					res.Header.Set("DPoP-Nonce", "challenge")
					return res
				}
				if proof["nonce"] != "challenge" {
					t.Fatal("missing server challenge")
				}
				res := syntheticResponse(200, `{"access_token":"second","refresh_token":"rotated","expires_in":1200}`)
				res.Header.Set("DPoP-Nonce", "next")
				return res
			default:
				t.Fatal("unexpected endpoint")
				return nil
			}
		},
	)
	ctx := t.Context()
	if _, err := login.Exchange(ctx, "wrong", code); err == nil {
		t.Fatal("wrong state accepted")
	}
	meta, err := login.Exchange(ctx, login.State, code)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := login.Exchange(ctx, login.State, code); err == nil {
		t.Fatal("callback accepted twice")
	}
	if meta["account_id"] != claims["sub"] || meta["id_token"] != nil || meta["client_secret"] != nil {
		t.Fatal("invalid identity projection")
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if err = json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	next, err := Refresh(ctx, cfg, login.client, stored)
	if err != nil {
		t.Fatal(err)
	}
	if refreshes != 2 || next["access_token"] != "second" || next["refresh_token"] != "rotated" ||
		next["dpop"].(map[string]any)["nonce"] != "next" || next["scope"] != planScope ||
		stored["access_token"] != "first" || stored["dpop"].(map[string]any)["nonce"] != nil {
		t.Fatal("incorrect rotation or mutation of original grant")
	}
	for _, field := range []string{"nonce", "aud", "iss", "exp", "sub", "azp"} {
		old := claims[field]
		claims[field] = "invalid"
		if field == "exp" {
			claims[field] = time.Now().Add(-time.Minute).Unix()
		}
		if field == "sub" {
			claims[field] = ""
		}
		if _, err := login.verifyIdentity(ctx, syntheticID(t, key, claims)); !errors.Is(err, errIdentity) {
			t.Fatalf("invalid %s accepted", field)
		}
		claims[field] = old
	}
	parts := strings.Split(syntheticID(t, key, claims), ".")
	parts[2] = "AA"
	if _, err := login.verifyIdentity(ctx, strings.Join(parts, ".")); !errors.Is(err, errIdentity) {
		t.Fatal("invalid signature accepted")
	}
}

func TestGoogleUltraFailClosed(t *testing.T) {
	for _, cfg := range []*config.Config{nil, {}, {GoogleUltra: config.GoogleUltraConfig{ClientVersion: "test/1"}}} {
		if _, err := Begin(cfg, CallbackPort); !errors.Is(err, ErrNotConfigured) || ExecutionConfigured(cfg) {
			t.Fatal("incomplete configuration enabled")
		}
	}
	cfg := syntheticConfig()
	cfg.GoogleUltra.ClientVersion = "invalid\nvalue"
	if IsConfigured(cfg) {
		t.Fatal("unsafe version accepted")
	}
	cfg = syntheticConfig()
	for _, body := range []string{
		`{"access_token":"fixture","refresh_token":"offline","scope":"wrong","expires_in":3600}`,
		fmt.Sprintf(`{"access_token":"fixture","scope":%q,"expires_in":3600}`, planScope),
	} {
		l, err := Begin(cfg, CallbackPort)
		if err != nil {
			t.Fatal(err)
		}
		l.client.Transport = syntheticTransport(
			func(*http.Request) *http.Response {
				return syntheticResponse(200, body)
			},
		)
		if _, err := l.Exchange(t.Context(), l.State, "code"); !errors.Is(err, ErrConsent) {
			t.Fatal(err)
		}
	}
	l, err := Begin(cfg, CallbackPort)
	if err != nil {
		t.Fatal(err)
	}
	l.expires = time.Now().Add(-time.Second)
	l.client.Transport = syntheticTransport(
		func(*http.Request) *http.Response {
			t.Fatal("unexpected exchange")
			return nil
		},
	)
	if _, err := l.Exchange(t.Context(), l.State, "code"); err == nil {
		t.Fatal("expired login accepted")
	}
	meta := map[string]any{"refresh_token": "synthetic"}
	if _, err := Refresh(context.Background(), cfg, l.client, meta); !errors.Is(err, errDevice) {
		t.Fatal(err)
	}
}
