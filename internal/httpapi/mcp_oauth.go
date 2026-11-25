package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"

	"lately/internal/mcpauth"
)

const (
	mcpReadScope         = "meals:read"
	mcpWriteScope        = "meals:write"
	MCPOAuthMetadataPath = "/.well-known/oauth-protected-resource/mcp"
)

type OAuthMCPTokenVerifier interface {
	Verify(context.Context, string) (mcpauth.Principal, error)
}

type protectedResourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

// NewOAuthMCPHandler exposes discovery and authenticates the request. A verified
// token cannot dispatch tools until account grants are available.
func NewOAuthMCPHandler(resource, issuer string, verifier OAuthMCPTokenVerifier) (http.Handler, error) {
	endpoint, err := mcpauth.ParseResourceURL(resource)
	if err != nil {
		return nil, err
	}
	if verifier == nil {
		return nil, errors.New("MCP OAuth token verifier is required")
	}
	publicOrigin := endpoint.Scheme + "://" + endpoint.Host
	challenge := fmt.Sprintf("Bearer resource_metadata=%q, scope=%q", publicOrigin+MCPOAuthMetadataPath, mcpReadScope)
	metadata := protectedResourceMetadata{
		Resource:             resource,
		AuthorizationServers: []string{issuer},
		ScopesSupported:      []string{mcpReadScope, mcpWriteScope},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+MCPOAuthMetadataPath, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, metadata)
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Authorization")) == 0 {
			w.Header().Set("WWW-Authenticate", challenge)
			writeJSON(w, http.StatusUnauthorized, apiError{Code: "unauthorized"})
			return
		}
		token, ok := bearerToken(r)
		if ok {
			if _, err := verifier.Verify(r.Context(), token); err == nil {
				writeJSON(w, http.StatusForbidden, apiError{Code: "access_denied"})
				return
			}
		}
		w.Header().Set("WWW-Authenticate", challenge+`, error="invalid_token"`)
		writeJSON(w, http.StatusUnauthorized, apiError{Code: "invalid_token"})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		origins := r.Header.Values("Origin")
		if !validOAuthMCPHost(r, endpoint.Host) || len(origins) > 1 ||
			(len(origins) == 1 && origins[0] != publicOrigin) {
			writeJSON(w, http.StatusForbidden, apiError{Code: "access_denied"})
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func validOAuthMCPHost(r *http.Request, publicHost string) bool {
	if r.Host == publicHost {
		return true
	}
	// A trusted HTTPS proxy can rewrite Host to the real loopback listener.
	// Public URLs come from configuration even when the proxy rewrites Host.
	local, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	return ok && local != nil && local.IP.IsLoopback() && r.Host == local.String()
}
