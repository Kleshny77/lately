package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

const MCPOAuthMetadataPath = "/.well-known/oauth-protected-resource/mcp"

type OAuthMCPTokenVerifier interface {
	Verify(context.Context, string) (mcpauth.Principal, error)
}

type OAuthMCPGrantResolver interface {
	Resolve(context.Context, string, mcpauth.Principal) (mcpauth.Grant, error)
}

type mcpOAuthAccountKey struct{}

type protectedResourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

// NewOAuthMCPHandler exposes discovery and checks the current grant on every MCP request.
func NewOAuthMCPHandler(store *nutrition.Store, resource, issuer string, verifier OAuthMCPTokenVerifier, grants OAuthMCPGrantResolver) (http.Handler, error) {
	endpoint, err := mcpauth.ParseResourceURL(resource)
	if err != nil {
		return nil, err
	}
	if verifier == nil {
		return nil, errors.New("MCP OAuth token verifier is required")
	}
	publicOrigin := endpoint.Scheme + "://" + endpoint.Host
	resourceChallenge := fmt.Sprintf("Bearer resource_metadata=%q", publicOrigin+MCPOAuthMetadataPath)
	challenge := fmt.Sprintf("%s, scope=%q", resourceChallenge, mcpauth.ScopeRead)
	metadata := protectedResourceMetadata{
		Resource:             resource,
		AuthorizationServers: []string{issuer},
		ScopesSupported:      []string{mcpauth.ScopeRead, mcpauth.ScopeWrite},
	}

	emptyTransport := streamableMealMCP(newMealMCPServer())
	authorizedAccount := func(ctx context.Context) string {
		account, _ := ctx.Value(mcpOAuthAccountKey{}).(string)
		return account
	}
	readTransport := newMealMCPTransport(store, authorizedAccount, true, false)
	writeTransport := newMealMCPTransport(store, authorizedAccount, false, true)
	readWriteTransport := newMealMCPTransport(store, authorizedAccount, true, true)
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
		if !ok {
			writeInvalidMCPToken(w, challenge)
			return
		}
		principal, err := verifier.Verify(r.Context(), token)
		if err != nil {
			writeInvalidMCPToken(w, challenge)
			return
		}
		if grants == nil {
			writeJSON(w, http.StatusForbidden, apiError{Code: "access_denied"})
			return
		}
		grant, err := grants.Resolve(r.Context(), resource, principal)
		switch {
		case err == nil && grant.AccountID != "":
			transport := emptyTransport
			canRead := slices.Contains(grant.Scopes, mcpauth.ScopeRead)
			canWrite := slices.Contains(grant.Scopes, mcpauth.ScopeWrite)
			switch {
			case canRead && canWrite:
				transport = readWriteTransport
			case canRead:
				transport = readTransport
			case canWrite:
				transport = writeTransport
			}
			r = r.WithContext(context.WithValue(r.Context(), mcpOAuthAccountKey{}, grant.AccountID))
			// The public Host has passed our check. Present the real listener
			// address to the SDK, which rejects public Hosts on loopback.
			if local := mcpLoopbackListener(r); local != nil && r.Host != local.String() {
				r = r.Clone(r.Context())
				r.Host = local.String()
			}
			transport.ServeHTTP(privateMCPResponse{w}, r)
		case errors.Is(err, mcpauth.ErrGrantDenied):
			writeJSON(w, http.StatusForbidden, apiError{Code: "access_denied"})
		case errors.Is(err, mcpauth.ErrGrantRevoked):
			writeInvalidMCPToken(w, challenge)
		case errors.Is(err, mcpauth.ErrInsufficientGrantScope):
			w.Header().Set("WWW-Authenticate", resourceChallenge+`, error="insufficient_scope"`)
			writeJSON(w, http.StatusForbidden, apiError{Code: "insufficient_scope"})
		default:
			writeJSON(w, http.StatusServiceUnavailable, apiError{Code: "storage_unavailable"})
		}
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
	local := mcpLoopbackListener(r)
	return local != nil && r.Host == local.String()
}

func mcpLoopbackListener(r *http.Request) *net.TCPAddr {
	local, _ := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if local != nil && local.IP.IsLoopback() {
		return local
	}
	return nil
}

func writeInvalidMCPToken(w http.ResponseWriter, challenge string) {
	w.Header().Set("WWW-Authenticate", challenge+`, error="invalid_token"`)
	writeJSON(w, http.StatusUnauthorized, apiError{Code: "invalid_token"})
}
