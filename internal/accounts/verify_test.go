package accounts

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

func TestVerifySignedIdentity(t *testing.T) {
	const issuer = "https://identity.example.test"
	const audience = "lately-test-client"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	foreignKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keys := &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}
	verifier := oidcVerifier{
		issuer: issuer, clientID: audience,
		verifier: oidc.NewVerifier(issuer, keys, &oidc.Config{ClientID: audience}),
	}
	now := time.Now()
	encode := base64.RawURLEncoding.EncodeToString
	for _, test := range []struct {
		name  string
		claim string
		value any
	}{
		{name: "valid"},
		{name: "wrong signature"},
		{name: "wrong issuer", claim: "iss", value: "https://other.example.test"},
		{name: "wrong audience", claim: "aud", value: "other-client"},
		{name: "additional audience", claim: "aud", value: []string{audience, "other-client"}},
		{name: "wrong authorized party", claim: "azp", value: "other-client"},
		{name: "expired", claim: "exp", value: now.Add(-time.Minute).Unix()},
		{name: "future issued-at", claim: "iat", value: now.Add(time.Hour).Unix()},
		{name: "missing nonce", claim: "nonce", value: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			claims := map[string]any{
				"iss": issuer, "sub": "test-subject", "aud": audience, "nonce": "test-nonce",
				"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
			}
			if test.claim != "" {
				claims[test.claim] = test.value
			}
			raw, err := json.Marshal(claims)
			if err != nil {
				t.Fatal(err)
			}
			payload := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(raw)
			digest := sha256.Sum256([]byte(payload))
			signingKey := key
			if test.name == "wrong signature" {
				signingKey = foreignKey
			}
			sig, err := rsa.SignPKCS1v15(rand.Reader, signingKey, crypto.SHA256, digest[:])
			if err != nil {
				t.Fatal(err)
			}
			identity, err := verifier.Verify(context.Background(), payload+"."+encode(sig))
			if test.name == "valid" {
				if err != nil || identity != (Identity{Issuer: issuer, Subject: "test-subject", Nonce: "test-nonce"}) {
					t.Fatalf("got %+v, %v", identity, err)
				}
			} else if !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("got %v, want ErrUnauthorized", err)
			}
		})
	}
}
