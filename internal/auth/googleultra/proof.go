package googleultra

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"time"
)

const keysURL = "https://www.googleapis.com/oauth2/v3/certs"

var (
	urlEncoding = base64.RawURLEncoding.Strict()
	errDevice   = errors.New("google-ultra: missing or invalid device key; sign in again")
	errIdentity = errors.New("google-ultra: Google ID token verification failed")
)

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return urlEncoding.EncodeToString(sum[:])
}

func publicJWK(key *ecdsa.PrivateKey) (map[string]any, error) {
	point, err := key.PublicKey.Bytes()
	if err != nil {
		return nil, errDevice
	}
	return map[string]any{
		"kty": "EC", "crv": "P-256",
		"x": urlEncoding.EncodeToString(point[1:33]), "y": urlEncoding.EncodeToString(point[33:]),
	}, nil
}

func deviceKey(binding map[string]any) (*ecdsa.PrivateKey, error) {
	jwk, _ := binding["jwk"].(map[string]any)
	raw, _ := jwk["d"].(string)
	data, err := urlEncoding.DecodeString(raw)
	if err != nil {
		return nil, errDevice
	}
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), data)
	if err != nil {
		return nil, errDevice
	}
	pub, err := publicJWK(key)
	if err != nil {
		return nil, err
	}
	for k, v := range pub {
		if jwk[k] != v {
			return nil, errDevice
		}
	}
	return key, nil
}

func proof(key *ecdsa.PrivateKey, jti, nonce string, issued time.Time) (string, error) {
	pub, err := publicJWK(key)
	if err != nil {
		return "", err
	}
	header, err := json.Marshal(map[string]any{"typ": "dpop+jwt", "alg": "ES256", "jwk": pub})
	if err != nil {
		return "", err
	}
	claims := map[string]any{"jti": jti, "iat": issued.Unix(), "htm": http.MethodPost, "htu": tokenURL}
	if nonce != "" {
		claims["nonce"] = nonce
	}
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	input := urlEncoding.EncodeToString(header) + "." + urlEncoding.EncodeToString(body)
	hash := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, key, hash[:])
	if err != nil {
		return "", err
	}
	var signature [64]byte
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return input + "." + urlEncoding.EncodeToString(signature[:]), nil
}

// Only keys published at Google's fixed JWKS endpoint may verify a login.
func (l *Login) verifyIdentity(ctx context.Context, token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errIdentity
	}
	var header struct{ Alg, Kid string }
	headerBytes, err := urlEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(headerBytes, &header) != nil || header.Alg != "RS256" || header.Kid == "" {
		return "", errIdentity
	}
	sig, err := urlEncoding.DecodeString(parts[2])
	if err != nil || len(sig) == 0 {
		return "", errIdentity
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, keysURL, nil)
	if err != nil {
		return "", err
	}
	var keys struct {
		Keys []struct{ Kty, Kid, Use, Alg, N, E string }
	}
	status, _, err := requestJSON(l.client, req, &keys)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", errIdentity
	}
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	for _, k := range keys.Keys {
		if k.Kty != "RSA" || k.Kid != header.Kid || k.Use != "sig" || k.Alg != "RS256" || k.E != "AQAB" {
			continue
		}
		n, err := urlEncoding.DecodeString(k.N)
		if err != nil || len(n) < 256 || len(n) > 1024 {
			return "", errIdentity
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: 65537}
		if rsa.VerifyPKCS1v15(pub, crypto.SHA256, hash[:], sig) != nil {
			return "", errIdentity
		}
		var c struct {
			Sub, Iss, Aud, Azp, Nonce string
			Exp, Iat                  int64
		}
		payload, err := urlEncoding.DecodeString(parts[1])
		now := time.Now()
		if err != nil || json.Unmarshal(payload, &c) != nil || strings.TrimSpace(c.Sub) == "" ||
			(c.Iss != "accounts.google.com" && c.Iss != "https://accounts.google.com") ||
			c.Aud != l.settings.ClientID || (c.Azp != "" && c.Azp != c.Aud) || c.Nonce != l.nonce ||
			c.Exp <= now.Unix() || c.Iat <= 0 || c.Iat > now.Add(time.Minute).Unix() || c.Iat >= c.Exp {
			return "", errIdentity
		}
		return c.Sub, nil
	}
	return "", errIdentity
}
