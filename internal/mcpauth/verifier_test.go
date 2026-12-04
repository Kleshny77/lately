package mcpauth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testIssuerPath = "/realms/mcp"
	testResource   = "https://mcp.example.test/mcp"
	testClientID   = "lately-mcp-pilot"
	discoveryPath  = testIssuerPath + "/.well-known/openid-configuration"
	keysPath       = testIssuerPath + "/certs"
)

type signingKey struct {
	id  string
	key *rsa.PrivateKey
}

func newSigningKey(t *testing.T, id string) *signingKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return &signingKey{id: id, key: key}
}

func (key *signingKey) jwt(t *testing.T, claims map[string]any, algorithm string) string {
	t.Helper()
	header, err := json.Marshal(map[string]string{"alg": algorithm, "typ": "JWT", "kid": key.id})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	unsigned := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	hash := crypto.SHA256
	sha256Digest := sha256.Sum256([]byte(unsigned))
	digest := sha256Digest[:]
	if algorithm == "RS384" {
		hash = crypto.SHA384
		sha384Digest := sha512.Sum384([]byte(unsigned))
		digest = sha384Digest[:]
	}
	signature, err := rsa.SignPKCS1v15(rand.Reader, key.key, hash, digest)
	if err != nil {
		t.Fatal(err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func (key *signingKey) jwks() map[string]any {
	public := key.key.PublicKey
	return map[string]any{"keys": []map[string]string{{
		"kid": key.id, "kty": "RSA", "alg": "RS256", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(public.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(public.E)).Bytes()),
	}}}
}

func testClaims(issuer string) map[string]any {
	now := time.Now()
	return map[string]any{
		"iss": issuer, "sub": "synthetic-subject", "aud": testResource,
		"exp": now.Add(time.Minute).Unix(), "nbf": now.Add(-time.Second).Unix(),
		"typ": "Bearer", "azp": testClientID, "scope": "meals:read meals:write",
	}
}

func newTestIssuer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	return server
}

func serveJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func TestVerifyKeycloakAccessToken(t *testing.T) {
	key := newSigningKey(t, "key-a")
	otherKey := newSigningKey(t, "key-a")
	nextKey := newSigningKey(t, "key-b")
	var published atomic.Pointer[signingKey]
	published.Store(key)
	var keyRequests atomic.Int32
	server := newTestIssuer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case discoveryPath:
			serveJSON(w, map[string]any{"issuer": "https://" + r.Host + testIssuerPath,
				"jwks_uri":                              "https://" + r.Host + keysPath,
				"id_token_signing_alg_values_supported": []string{"RS256", "RS384"},
			})
		case keysPath:
			keyRequests.Add(1)
			serveJSON(w, published.Load().jwks())
		default:
			http.NotFound(w, r)
		}
	})
	issuer := server.URL + testIssuerPath
	verifier, err := NewVerifier(t.Context(), issuer, testResource, testClientID, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	valid := testClaims(issuer)
	principal, err := verifier.Verify(t.Context(), key.jwt(t, valid, "RS256"))
	want := Principal{Issuer: issuer, Subject: "synthetic-subject", ClientID: testClientID, Scopes: []string{"meals:read", "meals:write"}}
	if err != nil || !reflect.DeepEqual(principal, want) {
		t.Fatalf("valid token: principal=%+v err=%v", principal, err)
	}
	diary := testClaims(issuer)
	diary["scope"] = "meals:read diary:read diary:transcript:read"
	principal, err = verifier.Verify(t.Context(), key.jwt(t, diary, "RS256"))
	want.Scopes = []string{ScopeRead, ScopeDiaryRead, ScopeDiaryTranscriptRead}
	if err != nil || !reflect.DeepEqual(principal, want) {
		t.Fatalf("diary token: principal=%+v err=%v", principal, err)
	}
	optional := testClaims(issuer)
	optional["aud"] = []string{testResource}
	delete(optional, "scope")
	delete(optional, "nbf")
	principal, err = verifier.Verify(t.Context(), key.jwt(t, optional, "RS256"))
	want.Scopes = nil
	if err != nil || !reflect.DeepEqual(principal, want) {
		t.Fatalf("valid token with optional claims omitted: principal=%+v err=%v", principal, err)
	}
	if count := keyRequests.Load(); count != 1 {
		t.Fatalf("expected cached keys, got %d key requests", count)
	}

	for _, test := range []struct {
		name  string
		claim string
		value any
	}{
		{"wrong issuer", "iss", "https://other.example.test"},
		{"wrong resource", "aud", testResource + "/elsewhere"},
		{"multiple audiences", "aud", []string{testResource, "https://other.example.test"}},
		{"expired", "exp", time.Now().Add(-time.Second).Unix()},
		{"missing expiration", "exp", nil},
		{"future not before", "nbf", time.Now().Add(time.Minute).Unix()},
		{"string not before", "nbf", "0"},
		{"missing subject", "sub", nil},
		{"blank subject", "sub", " "},
		{"invalid subject", "sub", "synthetic\u0000"},
		{"wrong client", "azp", "lately-rest-client"},
		{"missing client", "azp", nil},
		{"ID token", "typ", "ID"},
		{"refresh token", "typ", "Refresh"},
		{"missing type", "typ", nil},
		{"invalid scope", "scope", "meals:read\tmeals:write"},
	} {
		t.Run(test.name, func(t *testing.T) {
			claims := testClaims(issuer)
			if test.value == nil {
				delete(claims, test.claim)
			} else {
				claims[test.claim] = test.value
			}
			requireInvalidToken(t, verifier, key.jwt(t, claims, "RS256"))
		})
	}
	for _, claim := range []string{"iss", "sub", "aud", "typ", "azp", "exp"} {
		t.Run("case-sensitive "+claim, func(t *testing.T) {
			claims := testClaims(issuer)
			claims[strings.ToUpper(claim)] = claims[claim]
			delete(claims, claim)
			requireInvalidToken(t, verifier, key.jwt(t, claims, "RS256"))
		})
	}
	aliasedScope := testClaims(issuer)
	aliasedScope["scope"] = "meals:read"
	aliasedScope["ſcope"] = "meals:write"
	principal, err = verifier.Verify(t.Context(), key.jwt(t, aliasedScope, "RS256"))
	if err != nil || !reflect.DeepEqual(principal.Scopes, []string{"meals:read"}) {
		t.Fatalf("case alias changed scopes: principal=%+v err=%v", principal, err)
	}

	requireInvalidToken(t, verifier, otherKey.jwt(t, valid, "RS256"))
	requireInvalidToken(t, verifier, key.jwt(t, valid, "RS384"))
	requireInvalidToken(t, verifier, "mcp_read_synthetic")
	requireInvalidToken(t, verifier, strings.Repeat("a", maxAccessTokenBytes+1))

	requestsBeforeRotation := keyRequests.Load()
	published.Store(nextKey)
	valid["scope"] = "meals:read"
	rotatedToken := nextKey.jwt(t, valid, "RS256")
	rotationCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	retry := time.NewTicker(10 * time.Millisecond)
	defer retry.Stop()
	// The verifier can briefly share the preceding fetch after it has returned
	// old keys, while the dependency is still updating its in-flight state.
	for {
		principal, err = verifier.Verify(rotationCtx, rotatedToken)
		if err == nil {
			break
		}
		select {
		case <-rotationCtx.Done():
			t.Fatalf("valid token after signing key rotation: principal=%+v err=%v wait=%v", principal, err, rotationCtx.Err())
		case <-retry.C:
		}
	}
	want.Scopes = []string{"meals:read"}
	if !reflect.DeepEqual(principal, want) {
		t.Fatalf("valid token after signing key rotation: principal=%+v want=%+v", principal, want)
	}
	if count := keyRequests.Load(); count <= requestsBeforeRotation {
		t.Fatalf("expected a new JWKS fetch after signing key rotation: before=%d after=%d", requestsBeforeRotation, count)
	}
}

func TestVerifyAccessTokensForRegisteredClients(t *testing.T) {
	const secondClientID = "second/client,+%"
	const unknownClientID = "unregistered-client"
	const aliceClientID = "alice-client"
	const aliceResource = "https://voice.example.test/alice/webhook"
	key := newSigningKey(t, "registered-clients")
	var discoveries, keyRequests atomic.Int32
	server := newTestIssuer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case discoveryPath:
			discoveries.Add(1)
			serveJSON(w, map[string]string{
				"issuer":   "https://" + r.Host + testIssuerPath,
				"jwks_uri": "https://" + r.Host + keysPath,
			})
		case keysPath:
			keyRequests.Add(1)
			serveJSON(w, key.jwks())
		default:
			http.NotFound(w, r)
		}
	})
	issuer := server.URL + testIssuerPath
	for _, invalid := range [][]string{nil, {testClientID, ""}, {testClientID, testClientID}} {
		if _, err := NewVerifierForClients(t.Context(), issuer, testResource, invalid, server.Client()); err == nil {
			t.Fatalf("accepted invalid OAuth client configuration %v", invalid)
		}
	}
	if count := discoveries.Load(); count != 0 {
		t.Fatalf("expected invalid configuration to fail before discovery, got %d requests", count)
	}

	clientIDs := []string{testClientID, secondClientID}
	verifier, err := NewVerifierForClients(t.Context(), issuer, testResource, clientIDs, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	clientIDs[1] = unknownClientID
	for _, tt := range []struct {
		clientID string
		scopes   []string
	}{
		{testClientID, []string{ScopeRead, ScopeWrite}},
		{secondClientID, []string{ScopeRead}},
	} {
		claims := testClaims(issuer)
		claims["azp"] = tt.clientID
		claims["scope"] = strings.Join(tt.scopes, " ")
		principal, err := verifier.Verify(t.Context(), key.jwt(t, claims, "RS256"))
		want := Principal{Issuer: issuer, Subject: "synthetic-subject", ClientID: tt.clientID, Scopes: tt.scopes}
		if err != nil || !reflect.DeepEqual(principal, want) {
			t.Fatalf("client %q: principal=%+v err=%v, want %+v", tt.clientID, principal, err, want)
		}
	}
	if count := discoveries.Load(); count != 1 {
		t.Fatalf("expected shared issuer discovery, got %d requests", count)
	}
	if count := keyRequests.Load(); count != 1 {
		t.Fatalf("expected shared signing keys, got %d requests", count)
	}

	claims := testClaims(issuer)
	claims["azp"] = unknownClientID
	claims["AZP"] = secondClientID
	requireInvalidToken(t, verifier, key.jwt(t, claims, "RS256"))

	claims = testClaims(issuer)
	claims["azp"] = secondClientID
	claims["scope"] = "meals:read\tmeals:write"
	requireInvalidToken(t, verifier, key.jwt(t, claims, "RS256"))

	claims = testClaims(issuer)
	claims["azp"] = secondClientID
	claims["aud"] = aliceResource
	requireInvalidToken(t, verifier, key.jwt(t, claims, "RS256"))

	aliceVerifier, err := NewAliceVerifier(t.Context(), issuer, aliceResource, aliceClientID, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	requireInvalidToken(t, aliceVerifier, key.jwt(t, claims, "RS256"))
	claims["azp"] = aliceClientID
	claims["scope"] = "habits:write"
	principal, err := aliceVerifier.Verify(t.Context(), key.jwt(t, claims, "RS256"))
	if err != nil || principal.ClientID != aliceClientID {
		t.Fatalf("Alice token: principal=%+v err=%v", principal, err)
	}
	claims["aud"] = testResource
	requireInvalidToken(t, verifier, key.jwt(t, claims, "RS256"))
}

func requireInvalidToken(t *testing.T, verifier *Verifier, token string) {
	t.Helper()
	principal, err := verifier.Verify(t.Context(), token)
	if !errors.Is(err, ErrInvalidToken) || !reflect.DeepEqual(principal, Principal{}) {
		t.Fatalf("expected invalid token without principal, got %+v and %v", principal, err)
	}
}

func TestOAuthIssuerDiscoveryBoundary(t *testing.T) {
	for _, name := range []string{"wrong issuer", "foreign keys", "insecure keys", "redirect discovery", "oversized discovery"} {
		t.Run(name, func(t *testing.T) {
			var redirected atomic.Bool
			server := newTestIssuer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirected" {
					redirected.Store(true)
					http.NotFound(w, r)
					return
				}
				if r.URL.Path != discoveryPath {
					http.NotFound(w, r)
					return
				}
				origin := "https://" + r.Host
				metadata := map[string]string{"issuer": origin + testIssuerPath, "jwks_uri": origin + keysPath}
				switch name {
				case "wrong issuer":
					metadata["issuer"] += "/wrong"
				case "foreign keys":
					metadata["jwks_uri"] = "https://other.example.test/certs"
				case "insecure keys":
					metadata["jwks_uri"] = "http://" + r.Host + keysPath
				case "redirect discovery":
					http.Redirect(w, r, "/redirected", http.StatusFound)
					return
				case "oversized discovery":
					metadata["padding"] = strings.Repeat("x", maxProviderResponseBytes)
				}
				serveJSON(w, metadata)
			})
			if verifier, err := NewVerifier(t.Context(), server.URL+testIssuerPath, testResource, testClientID, server.Client()); err == nil || verifier != nil {
				t.Fatalf("bad discovery accepted: verifier=%v err=%v", verifier, err)
			}
			if redirected.Load() {
				t.Fatal("followed a redirect from discovery")
			}
		})
	}
}

func TestOAuthSigningKeysBoundary(t *testing.T) {
	key := newSigningKey(t, "key")
	for _, name := range []string{"redirect signing keys", "oversized signing keys"} {
		t.Run(name, func(t *testing.T) {
			var redirected atomic.Bool
			server := newTestIssuer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case discoveryPath:
					origin := "https://" + r.Host
					serveJSON(w, map[string]string{"issuer": origin + testIssuerPath, "jwks_uri": origin + keysPath})
				case keysPath:
					if name == "redirect signing keys" {
						http.Redirect(w, r, "/redirected", http.StatusFound)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if err := json.NewEncoder(w).Encode(key.jwks()); err == nil {
						_, _ = w.Write(bytes.Repeat([]byte(" "), maxProviderResponseBytes))
					}
				case "/redirected":
					redirected.Store(true)
					serveJSON(w, key.jwks())
				default:
					http.NotFound(w, r)
				}
			})
			issuer := server.URL + testIssuerPath
			verifier, err := NewVerifier(t.Context(), issuer, testResource, testClientID, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			requireInvalidToken(t, verifier, key.jwt(t, testClaims(issuer), "RS256"))
			if redirected.Load() {
				t.Fatal("followed a redirect from signing keys")
			}
		})
	}
}

func TestParseResourceURL(t *testing.T) {
	if parsed, err := ParseResourceURL(testResource); err != nil || parsed.String() != testResource {
		t.Fatalf("valid resource URL: %v, %v", parsed, err)
	}
	for _, resource := range []string{
		"http://mcp.example.test/mcp", "https://MCP.example.test/mcp",
		"https://mcp.example.test/mcp/", "https://mcp.example.test/%6dcp",
		"https://mcp.example.test/mcp?other=scope", "https://mcp.example.test/mcp?",
		"https://mcp.example.test/mcp#fragment", "https://mcp.example.test/mcp#",
		"https://user@mcp.example.test/mcp", "https://mcp.example.test:65536/mcp",
		"https://mcp.example.test:/mcp", "https://%E2%98%83.example.test/mcp",
		"https://[fe80::1%25en0]/mcp",
	} {
		if parsed, err := ParseResourceURL(resource); err == nil || parsed != nil {
			t.Errorf("accepted resource URL %q: %v, %v", resource, parsed, err)
		}
	}
}

func TestParseWebOrigin(t *testing.T) {
	for _, raw := range []string{"", "https://app.example.test", "https://app.example.test:8443/"} {
		origin, err := ParseWebOrigin(raw)
		if err != nil || origin != strings.TrimSuffix(raw, "/") {
			t.Errorf("ParseWebOrigin(%q) = %q, %v", raw, origin, err)
		}
	}
	for _, raw := range []string{
		"http://app.example.test", "//app.example.test", "https://", "https://app.example.test:",
		"https://app.example.test:65536", "https://user@app.example.test", "https://app.example.test/?",
		"https://app.example.test/#", "https://app.example.test/mcp", "https://app.example.test/%2F",
	} {
		if origin, err := ParseWebOrigin(raw); err == nil {
			t.Errorf("ParseWebOrigin accepted %q as %q", raw, origin)
		}
	}
}
