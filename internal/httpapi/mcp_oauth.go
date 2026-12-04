package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"

	"lately/internal/diary"
	"lately/internal/habits"
	"lately/internal/healthweight"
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
	return NewOAuthMCPHandlerWithDiary(store, nil, resource, issuer, verifier, grants)
}

// NewOAuthMCPHandlerWithDiary adds diary reading if the store and grant resolver are configured.
func NewOAuthMCPHandlerWithDiary(store *nutrition.Store, diaryStore *diary.Store, resource, issuer string, verifier OAuthMCPTokenVerifier, grants OAuthMCPGrantResolver) (http.Handler, error) {
	return NewOAuthMCPHandlerWithWebOrigin(store, diaryStore, resource, issuer, verifier, grants, "")
}

// NewOAuthMCPHandlerWithWebOrigin optionally builds meal deep links from a configured web origin.
func NewOAuthMCPHandlerWithWebOrigin(store *nutrition.Store, diaryStore *diary.Store, resource, issuer string, verifier OAuthMCPTokenVerifier, grants OAuthMCPGrantResolver, rawWebOrigin string) (http.Handler, error) {
	return NewOAuthMCPHandlerWithOptions(store, resource, issuer, verifier, grants, OAuthMCPOptions{DiaryStore: diaryStore, WebOrigin: rawWebOrigin})
}

type OAuthMCPOptions struct {
	DiaryStore  *diary.Store
	HabitStore  *habits.Store
	WeightStore *healthweight.Store
	WebOrigin   string
}

// NewOAuthMCPHandlerWithOptions exposes optional tools through current owner grants.
func NewOAuthMCPHandlerWithOptions(store *nutrition.Store, resource, issuer string, verifier OAuthMCPTokenVerifier, grants OAuthMCPGrantResolver, options OAuthMCPOptions) (http.Handler, error) {
	mcpResource, err := mcpauth.NewMCPResource(resource, "")
	if err != nil {
		return nil, err
	}
	return NewOAuthMCPHandlerForResource(store, mcpResource, issuer, verifier, grants, options)
}

// NewOAuthMCPHandlerForResource uses the selected OAuth audience without changing the upstream HTTP boundary.
func NewOAuthMCPHandlerForResource(store *nutrition.Store, mcpResource mcpauth.MCPResource, issuer string, verifier OAuthMCPTokenVerifier, grants OAuthMCPGrantResolver, options OAuthMCPOptions) (http.Handler, error) {
	webOrigin, err := mcpauth.ParseWebOrigin(options.WebOrigin)
	if err != nil {
		return nil, err
	}
	resource := mcpResource.Audience()
	if resource == "" {
		return nil, errors.New("MCP OAuth resource is required")
	}
	if verifier == nil {
		return nil, errors.New("MCP OAuth token verifier is required")
	}
	endpoint := mcpResource.UpstreamURL()
	publicOrigin := endpoint.Scheme + "://" + endpoint.Host
	resourceChallenge := fmt.Sprintf("Bearer resource_metadata=%q", publicOrigin+MCPOAuthMetadataPath)
	challenge := fmt.Sprintf("%s, scope=%q", resourceChallenge, mcpauth.ScopeRead)
	metadata := protectedResourceMetadata{
		Resource:             resource,
		AuthorizationServers: []string{issuer},
		ScopesSupported:      []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite},
	}
	diaryEnabled := options.DiaryStore != nil && grants != nil
	habitsEnabled := options.HabitStore != nil && grants != nil
	weightEnabled := options.WeightStore != nil && grants != nil
	if diaryEnabled {
		metadata.ScopesSupported = append(metadata.ScopesSupported, mcpauth.ScopeDiaryRead, mcpauth.ScopeDiaryTranscriptRead)
	}

	if habitsEnabled {
		metadata.ScopesSupported = append(metadata.ScopesSupported, mcpauth.ScopeHabitsRead)
	}
	if weightEnabled {
		metadata.ScopesSupported = append(metadata.ScopesSupported, mcpauth.ScopeWeightRead)
	}

	authorizedAccount := func(ctx context.Context) string {
		account, _ := ctx.Value(mcpOAuthAccountKey{}).(string)
		return account
	}
	const (
		withoutDiary = iota
		withDiaryEvents
		withDiaryTranscript
	)
	const habitScopeMask = 1 << 3
	const weightScopeMask = 1 << 4
	var transports [2 * weightScopeMask][withDiaryTranscript + 1]http.Handler
	for mask := range transports {
		if (!habitsEnabled && mask&habitScopeMask != 0) || (!weightEnabled && mask&weightScopeMask != 0) {
			continue
		}
		for disclosure := range transports[mask] {
			if !diaryEnabled && disclosure != withoutDiary {
				continue
			}
			server := newMealMCPServer()
			registerMealMCPTools(server, store, authorizedAccount, mask&1 != 0, mask&2 != 0, mask&4 != 0, webOrigin)
			if disclosure != withoutDiary {
				registerDiaryDayTool(server, options.DiaryStore, authorizedAccount, disclosure == withDiaryTranscript)
			}
			if mask&habitScopeMask != 0 {
				registerRemainingHabitsTool(server, options.HabitStore, authorizedAccount)
			}
			if mask&weightScopeMask != 0 {
				registerLatestWeightTool(server, options.WeightStore, authorizedAccount)
			}
			transports[mask][disclosure] = streamableMealMCP(server)
		}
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
			hasScope := func(scope string) bool {
				return slices.Contains(grant.Scopes, scope) && slices.Contains(principal.Scopes, scope)
			}
			mask := 0
			for bit, scope := range []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite} {
				if hasScope(scope) {
					mask |= 1 << bit
				}
			}
			if habitsEnabled && hasScope(mcpauth.ScopeHabitsRead) {
				mask |= habitScopeMask
			}
			if weightEnabled && hasScope(mcpauth.ScopeWeightRead) {
				mask |= weightScopeMask
			}
			disclosure := withoutDiary
			if diaryEnabled && hasScope(mcpauth.ScopeDiaryRead) {
				disclosure = withDiaryEvents
				if hasScope(mcpauth.ScopeDiaryTranscriptRead) {
					disclosure = withDiaryTranscript
				}
			}
			transport := transports[mask][disclosure]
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
