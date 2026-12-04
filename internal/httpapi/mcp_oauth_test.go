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
	calls     []string
	principal mcpauth.Principal
}

func (v *oauthMCPVerifierStub) Verify(_ context.Context, token string) (mcpauth.Principal, error) {
	v.calls = append(v.calls, token)
	if token == "synthetic-verified" {
		return v.principal, nil
	}
	return mcpauth.Principal{}, errors.New("private verifier diagnostics")
}

func TestOAuthMCPMetadataAndChallenge(t *testing.T) {
	const origin = "https://mcp.example.test"
	const issuer = "https://auth.example.test/realms/pilot"
	const metadataChallenge = `Bearer resource_metadata="https://mcp.example.test/.well-known/oauth-protected-resource/mcp"`
	const challenge = metadataChallenge + `, scope="meals:read"`
	verifier := &oauthMCPVerifierStub{}
	handler, err := NewOAuthMCPHandler(nil, origin+"/mcp", issuer, verifier, nil)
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
		ScopesSupported:      []string{"meals:read", "meals:write", "inventory:write"},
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
	handler, err := NewOAuthMCPHandler(nil, origin+"/mcp", "https://auth.example.test", verifier, nil)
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

func TestOAuthMCPTunnelKeepsTheUpstreamBoundary(t *testing.T) {
	const origin = "https://mcp.example.test"
	const issuer = "https://auth.example.test/realms/pilot"
	const tunnelID = "tunnel_0123456789abcdef0123456789abcdef"
	const audience = "https://api.openai.com/v1/mcp/" + tunnelID
	resource, err := mcpauth.NewMCPResource(origin+"/mcp", tunnelID)
	if err != nil {
		t.Fatal(err)
	}
	var resolvedResource string
	resolver := oauthGrantResolverFunc(func(_ context.Context, resource string, _ mcpauth.Principal) (mcpauth.Grant, error) {
		resolvedResource = resource
		return mcpauth.Grant{}, mcpauth.ErrGrantDenied
	})
	verifier := &oauthMCPVerifierStub{}
	handler, err := NewOAuthMCPHandlerForResource(nil, resource, issuer, verifier, resolver, OAuthMCPOptions{})
	if err != nil {
		t.Fatal(err)
	}

	metadataRequest := httptest.NewRequest(http.MethodGet, origin+MCPOAuthMetadataPath, nil)
	metadataResponse := httptest.NewRecorder()
	handler.ServeHTTP(metadataResponse, metadataRequest)
	var metadata protectedResourceMetadata
	if err := json.Unmarshal(metadataResponse.Body.Bytes(), &metadata); err != nil ||
		metadataResponse.Code != http.StatusOK || metadata.Resource != audience ||
		!reflect.DeepEqual(metadata.AuthorizationServers, []string{issuer}) {
		t.Fatalf("metadata = %+v, HTTP %d, %v", metadata, metadataResponse.Code, err)
	}

	request := httptest.NewRequest(http.MethodPost, origin+"/mcp", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if got := response.Header().Get("WWW-Authenticate"); response.Code != http.StatusUnauthorized ||
		got != `Bearer resource_metadata="`+origin+MCPOAuthMetadataPath+`", scope="meals:read"` {
		t.Fatalf("upstream challenge = HTTP %d %q", response.Code, got)
	}

	request.Header.Set("Authorization", "Bearer synthetic-verified")
	request.Header.Set("Origin", "https://api.openai.com")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden || len(verifier.calls) != 0 {
		t.Fatalf("audience origin reached the verifier: HTTP %d, %v", response.Code, verifier.calls)
	}

	request.Header.Set("Origin", origin)
	request.Host = "api.openai.com"
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden || len(verifier.calls) != 0 {
		t.Fatalf("audience host reached the verifier: HTTP %d, %v", response.Code, verifier.calls)
	}

	request.Host = request.URL.Host
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden || resolvedResource != audience || len(verifier.calls) != 1 {
		t.Fatalf("grant resolution = HTTP %d, %q, %v", response.Code, resolvedResource, verifier.calls)
	}
}

type oauthGrantResolverFunc func(context.Context, string, mcpauth.Principal) (mcpauth.Grant, error)

func (resolve oauthGrantResolverFunc) Resolve(ctx context.Context, resource string, principal mcpauth.Principal) (mcpauth.Grant, error) {
	return resolve(ctx, resource, principal)
}

func TestOAuthMCPResolvesGrantForEachRequest(t *testing.T) {
	const origin = "https://mcp.example.test"
	const resource = origin + "/mcp"
	const issuer = "https://auth.example.test/realms/pilot"
	const metadataChallenge = `Bearer resource_metadata="https://mcp.example.test/.well-known/oauth-protected-resource/mcp"`
	const challenge = metadataChallenge + `, scope="meals:read"`
	principal := mcpauth.Principal{
		Issuer: issuer, Subject: "synthetic-owner", ClientID: "synthetic-client",
		Scopes: []string{mcpauth.ScopeRead},
	}
	verifier := &oauthMCPVerifierStub{principal: principal}
	var grantErr error
	var resolves int
	resolver := oauthGrantResolverFunc(func(_ context.Context, gotResource string, gotPrincipal mcpauth.Principal) (mcpauth.Grant, error) {
		resolves++
		if gotResource != resource || !reflect.DeepEqual(gotPrincipal, principal) {
			t.Fatalf("resolved resource %q and principal %+v", gotResource, gotPrincipal)
		}
		return mcpauth.Grant{AccountID: "private-account-id", Scopes: []string{mcpauth.ScopeRead}}, grantErr
	})
	handler, err := NewOAuthMCPHandler(nil, resource, issuer, verifier, resolver)
	if err != nil {
		t.Fatal(err)
	}

	send := func(host, token, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, resource, strings.NewReader(body))
		request.Host = host
		local := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4140}
		request = request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey, local))
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Origin", origin)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if !strings.Contains(response.Header().Get("Cache-Control"), "no-store") ||
			strings.Contains(response.Body.String(), "private-") {
			t.Fatalf("unexpected cache header or private details: %q %q",
				response.Header().Get("Cache-Control"), response.Body.String())
		}
		return response
	}

	if response := send("mcp.example.test", "synthetic-invalid", initializeMCP); response.Code != http.StatusUnauthorized || resolves != 0 {
		t.Fatalf("invalid token status %d, resolves %d", response.Code, resolves)
	}
	if response := send("mcp.example.test", "synthetic-verified", initializeMCP); response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `"protocolVersion"`) || resolves != 1 {
		t.Fatalf("initialization status %d, body %q, resolves %d", response.Code, response.Body.String(), resolves)
	}

	const listTools = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	response := send("127.0.0.1:4140", "synthetic-verified", listTools)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"name":"get_meal"`) || resolves != 2 {
		t.Fatalf("tools status %d, body %q, resolves %d", response.Code, response.Body.String(), resolves)
	}

	for _, tt := range []struct {
		name, code, challenge string
		err                   error
		status                int
	}{
		{"revoked after initialization", "invalid_token", challenge + `, error="invalid_token"`, mcpauth.ErrGrantRevoked, http.StatusUnauthorized},
		{"missing or unrelated grant", "access_denied", "", mcpauth.ErrGrantDenied, http.StatusForbidden},
		{"empty scope intersection", "insufficient_scope", metadataChallenge + `, error="insufficient_scope"`, mcpauth.ErrInsufficientGrantScope, http.StatusForbidden},
		{"storage unavailable", "storage_unavailable", "", errors.New("private-database-diagnostics"), http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			grantErr = tt.err
			response := send("mcp.example.test", "synthetic-verified", listTools)
			if response.Code != tt.status || response.Header().Get("WWW-Authenticate") != tt.challenge ||
				response.Body.String() != `{"code":"`+tt.code+"\"}\n" {
				t.Fatalf("status %d, challenge %q, body %q", response.Code,
					response.Header().Get("WWW-Authenticate"), response.Body.String())
			}
		})
	}
	if resolves != 6 {
		t.Fatalf("resolved %d requests, want 6", resolves)
	}
}
