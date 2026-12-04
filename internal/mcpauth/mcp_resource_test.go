package mcpauth

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

const (
	testTunnelID       = "tunnel_0123456789abcdef0123456789abcdef"
	testTunnelAudience = "https://api.openai.com/v1/mcp/" + testTunnelID
)

func TestNewMCPResource(t *testing.T) {
	for _, tt := range []struct {
		name, upstream, tunnelID, audience string
	}{
		{name: "direct", upstream: testResource, audience: testResource},
		{name: "tunnel", upstream: testResource, tunnelID: testTunnelID, audience: testTunnelAudience},
		{name: "namespaced tunnel", upstream: testResource, tunnelID: "tunnel_ab12_0123456789abcdef0123456789abcdef",
			audience: "https://api.openai.com/v1/mcp/tunnel_ab12_0123456789abcdef0123456789abcdef"},
		{name: "wrong upstream", upstream: testTunnelAudience, tunnelID: testTunnelID},
		{name: "HTTP upstream", upstream: "http://mcp.example.test/mcp", tunnelID: testTunnelID},
		{name: "missing upstream", tunnelID: testTunnelID},
		{name: "full URL", upstream: testResource, tunnelID: testTunnelAudience},
		{name: "upper case", upstream: testResource, tunnelID: strings.ToUpper(testTunnelID)},
		{name: "short ID", upstream: testResource, tunnelID: testTunnelID[:len(testTunnelID)-1]},
		{name: "URL path", upstream: testResource, tunnelID: testTunnelID + "/other"},
		{name: "URL query", upstream: testResource, tunnelID: testTunnelID + "?other"},
		{name: "newline", upstream: testResource, tunnelID: testTunnelID + "\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NewMCPResource(tt.upstream, tt.tunnelID)
			if tt.audience == "" {
				if err == nil || got.Audience() != "" {
					t.Fatalf("invalid configuration = %+v, %v", got, err)
				}
				return
			}
			upstream := got.UpstreamURL()
			if err != nil || got.Audience() != tt.audience || upstream.String() != tt.upstream {
				t.Fatalf("resource = %+v, %v", got, err)
			}
		})
	}
}

func TestTunnelMCPVerifierRequiresExactResourceAudience(t *testing.T) {
	key := newSigningKey(t, "tunnel")
	server := newTestIssuer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case discoveryPath:
			serveJSON(w, map[string]string{
				"issuer": "https://" + r.Host + testIssuerPath, "jwks_uri": "https://" + r.Host + keysPath,
			})
		case keysPath:
			serveJSON(w, key.jwks())
		default:
			http.NotFound(w, r)
		}
	})
	issuer := server.URL + testIssuerPath
	resource, err := NewMCPResource(testResource, testTunnelID)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := resource.NewVerifierForClients(t.Context(), issuer, []string{testClientID}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	directVerifier, err := NewVerifier(t.Context(), issuer, testResource, testClientID, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	tunnelClaims := testClaims(issuer)
	tunnelClaims["aud"] = testTunnelAudience
	if _, err := directVerifier.Verify(t.Context(), key.jwt(t, tunnelClaims, "RS256")); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("direct verifier accepted the tunnel audience: %v", err)
	}

	for _, tt := range []struct {
		name     string
		audience any
		want     bool
	}{
		{"configured tunnel", testTunnelAudience, true},
		{"single audience array", []string{testTunnelAudience}, true},
		{"local upstream", testResource, false},
		{"different tunnel", testTunnelAudience[:len(testTunnelAudience)-1] + "0", false},
		{"tunnel plus upstream", []string{testTunnelAudience, testResource}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claims := testClaims(issuer)
			claims["aud"] = tt.audience
			principal, err := verifier.Verify(t.Context(), key.jwt(t, claims, "RS256"))
			if tt.want {
				if err != nil || principal.ClientID != testClientID || principal.Subject != "synthetic-subject" {
					t.Fatalf("valid principal = %+v, %v", principal, err)
				}
			} else if !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("unexpected verification of %v: %v", tt.audience, err)
			}
		})
	}
}
