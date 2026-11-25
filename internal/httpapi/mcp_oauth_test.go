package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"lately/internal/mcpauth"
)

type oauthMCPVerifierStub struct {
	calls []string
}

func (v *oauthMCPVerifierStub) Verify(_ context.Context, token string) (mcpauth.Principal, error) {
	v.calls = append(v.calls, token)
	if token == "synthetic-verified" {
		return mcpauth.Principal{}, nil
	}
	return mcpauth.Principal{}, errors.New("private verifier diagnostics")
}

func TestOAuthMCPMetadataAndChallenge(t *testing.T) {
	const origin = "https://mcp.example.test"
	const issuer = "https://auth.example.test/realms/pilot"
	const challenge = `Bearer resource_metadata="https://mcp.example.test/.well-known/oauth-protected-resource/mcp", scope="meals:read"`
	verifier := &oauthMCPVerifierStub{}
	handler, err := NewOAuthMCPHandler(origin+"/mcp", issuer, verifier)
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodGet, origin+MCPOAuthMetadataPath, nil)
	request.Header.Set("Forwarded", `host="untrusted.example.test";proto=http`)
	request.Header.Set("X-Forwarded-Host", "untrusted.example.test")
	request.Header.Set("X-Forwarded-Proto", "http")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("metadata status %d and cache policy %q", response.Code, response.Header().Get("Cache-Control"))
	}
	var metadata protectedResourceMetadata
	if err := json.Unmarshal(response.Body.Bytes(), &metadata); err != nil {
		t.Fatal(err)
	}
	wantMetadata := protectedResourceMetadata{
		Resource:             origin + "/mcp",
		AuthorizationServers: []string{issuer},
		ScopesSupported:      []string{"meals:read", "meals:write"},
	}
	if !reflect.DeepEqual(metadata, wantMetadata) {
		t.Fatalf("metadata = %+v, want %+v", metadata, wantMetadata)
	}

	for _, tt := range []struct {
		name, bodyCode, challenge string
		authorization             []string
		status                    int
	}{
		{"no credential", "unauthorized", challenge, nil, http.StatusUnauthorized},
		{"malformed bearer", "invalid_token", challenge + `, error="invalid_token"`, []string{"Bearer"}, http.StatusUnauthorized},
		{"invalid bearer", "invalid_token", challenge + `, error="invalid_token"`, []string{"Bearer synthetic-invalid"}, http.StatusUnauthorized},
		{"conflicting bearer", "invalid_token", challenge + `, error="invalid_token"`, []string{"Bearer synthetic-verified", "Bearer synthetic-invalid"}, http.StatusUnauthorized},
		{"verified but no grants", "access_denied", "", []string{"Bearer synthetic-verified"}, http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, origin+"/mcp", strings.NewReader(`{"method":"tools/call"}`))
			for _, value := range tt.authorization {
				request.Header.Add("Authorization", value)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != tt.status || response.Header().Get("WWW-Authenticate") != tt.challenge {
				t.Fatalf("status %d, challenge %q; want %d, %q", response.Code, response.Header().Get("WWW-Authenticate"), tt.status, tt.challenge)
			}
			if got := response.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", got)
			}
			if got := response.Body.String(); got != `{"code":"`+tt.bodyCode+"\"}\n" {
				t.Fatalf("unexpected response contents %q", got)
			}
		})
	}
	if want := []string{"synthetic-invalid", "synthetic-verified"}; !reflect.DeepEqual(verifier.calls, want) {
		t.Fatalf("verifier calls = %v, want %v", verifier.calls, want)
	}
}

func TestOAuthMCPBoundary(t *testing.T) {
	const origin = "https://mcp.example.test"
	verifier := &oauthMCPVerifierStub{}
	handler, err := NewOAuthMCPHandler(origin+"/mcp", "https://auth.example.test", verifier)
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name, host, localIP string
		origins             []string
		status              int
	}{
		{"canonical", "mcp.example.test", "", []string{origin}, http.StatusUnauthorized},
		{"native client", "mcp.example.test", "", nil, http.StatusUnauthorized},
		{"trusted proxy", "127.0.0.1:4140", "127.0.0.1", []string{origin}, http.StatusUnauthorized},
		{"nonlocal listener", "192.0.2.1:4140", "192.0.2.1", nil, http.StatusForbidden},
		{"incorrect loopback port", "127.0.0.1:4141", "127.0.0.1", nil, http.StatusForbidden},
		{"foreign host", "untrusted.example.test", "", nil, http.StatusForbidden},
		{"foreign origin", "mcp.example.test", "", []string{"https://untrusted.example.test"}, http.StatusForbidden},
		{"multiple origins", "mcp.example.test", "", []string{origin, origin}, http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, origin+"/mcp", nil)
			request.Host = tt.host
			request.Header.Set("X-Forwarded-Host", "mcp.example.test")
			request.Header.Set("X-Forwarded-Proto", "https")
			for _, value := range tt.origins {
				request.Header.Add("Origin", value)
			}
			if tt.localIP != "" {
				local := &net.TCPAddr{IP: net.ParseIP(tt.localIP), Port: 4140}
				request = request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey, local))
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != tt.status {
				t.Fatalf("status = %d, want %d", response.Code, tt.status)
			}
		})
	}
}
