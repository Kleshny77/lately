package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"lately/internal/accounts"
	"lately/internal/mcpauth"
)

const (
	MCPGrantPath                  = "/v1/mcp/grant"
	MCPDiaryGrantPath             = "/v1/mcp/grant/diary"
	MCPConnectionsPath            = "/v1/mcp/connections"
	MCPConnectionGrantPath        = "/v1/mcp/connections/grant"
	MCPConnectionDiaryGrantPath   = "/v1/mcp/connections/diary"
	MCPConnectionCookingGrantPath = "/v1/mcp/connections/cooking"
)

type MCPGrantManager interface {
	Set(context.Context, string, mcpauth.GrantBinding, []string) (mcpauth.Grant, error)
	Revoke(context.Context, string, mcpauth.GrantBinding) error
}

type mcpGrantScopes struct {
	Scopes []string `json:"scopes"`
}

type mcpDiaryGrantManager interface {
	DiaryAccess(context.Context, string, mcpauth.GrantBinding) (mcpauth.DiaryAccess, error)
	SetDiaryAccess(context.Context, string, mcpauth.GrantBinding, mcpauth.DiaryAccess) error
}

type mcpDiaryGrantAccess struct {
	Access mcpauth.DiaryAccess `json:"access"`
}

type mcpConnectionGrantManager interface {
	MCPGrantManager
	mcpDiaryGrantManager
	RepeatCookingAccess(context.Context, string, mcpauth.GrantBinding) (bool, error)
	SetRepeatCookingAccess(context.Context, string, mcpauth.GrantBinding, bool) error
}

type mcpCookingGrantAccess struct {
	Enabled bool `json:"enabled"`
}

type mcpOwnerAuthorizer interface {
	CheckOwner(ctx context.Context, accountID, issuer, subject string) error
}

type mcpConnection struct {
	ClientID string `json:"client_id"`
}

type mcpConnectionList struct {
	Connections []mcpConnection `json:"connections"`
}

// NewMCPGrantManagementHandler serves the configured grant using first-party sessions.
func NewMCPGrantManagementHandler(sessions sessions, binding mcpauth.GrantBinding, grants MCPGrantManager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT "+MCPGrantPath, withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
		setMCPGrant(w, r, account, binding, grants)
	}))
	mux.HandleFunc("DELETE "+MCPGrantPath, withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
		revokeMCPGrant(w, r, account, binding, grants)
	}))
	return noStoreMCPGrantManagement(mux)
}

// NewMCPDiaryGrantManagementHandler serves the diary setting for the configured grant.
func NewMCPDiaryGrantManagementHandler(sessions sessions, binding mcpauth.GrantBinding, grants mcpDiaryGrantManager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+MCPDiaryGrantPath, withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
		if r.URL.RawQuery != "" {
			invalid(w, "query")
			return
		}
		readMCPDiaryGrant(w, r, account, binding, grants)
	}))
	mux.HandleFunc("PUT "+MCPDiaryGrantPath, withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
		setMCPDiaryGrant(w, r, account, binding, grants)
	}))
	return noStoreMCPGrantManagement(mux)
}

// NewMCPConnectionsHandler lists the configured clients for the configured owner.
func NewMCPConnectionsHandler(sessions sessions, issuer, subject string, clientIDs []string, owner mcpOwnerAuthorizer) http.Handler {
	list := mcpConnectionList{Connections: make([]mcpConnection, len(clientIDs))}
	for index, clientID := range clientIDs {
		list.Connections[index] = mcpConnection{ClientID: clientID}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+MCPConnectionsPath, withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
		if r.URL.RawQuery != "" {
			invalid(w, "query")
			return
		}
		if !readEmptyBody(w, r) {
			return
		}
		if err := owner.CheckOwner(r.Context(), account, issuer, subject); err != nil {
			writeMCPGrantError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, list)
	}))
	return noStoreMCPGrantManagement(mux)
}

// NewMCPConnectionManagementHandler serves grant operations for configured clients.
func NewMCPConnectionManagementHandler(sessions sessions, bindings map[string]mcpauth.GrantBinding, grants mcpConnectionGrantManager) http.Handler {
	mux := http.NewServeMux()
	withConnection := func(next func(http.ResponseWriter, *http.Request, string, mcpauth.GrantBinding)) http.HandlerFunc {
		return withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
			query, ok := readQuery(w, r)
			if !ok {
				return
			}
			clients := query["client_id"]
			if len(query) != 1 || len(clients) != 1 || clients[0] == "" {
				invalid(w, "query")
				return
			}
			binding, ok := bindings[clients[0]]
			if !ok {
				writeMCPGrantError(w, mcpauth.ErrGrantDenied)
				return
			}
			next(w, r, account, binding)
		})
	}
	mux.HandleFunc("PUT "+MCPConnectionGrantPath, withConnection(func(w http.ResponseWriter, r *http.Request, account string, binding mcpauth.GrantBinding) {
		setMCPGrant(w, r, account, binding, grants)
	}))
	mux.HandleFunc("DELETE "+MCPConnectionGrantPath, withConnection(func(w http.ResponseWriter, r *http.Request, account string, binding mcpauth.GrantBinding) {
		revokeMCPGrant(w, r, account, binding, grants)
	}))
	mux.HandleFunc("GET "+MCPConnectionDiaryGrantPath, withConnection(func(w http.ResponseWriter, r *http.Request, account string, binding mcpauth.GrantBinding) {
		readMCPDiaryGrant(w, r, account, binding, grants)
	}))
	mux.HandleFunc("PUT "+MCPConnectionDiaryGrantPath, withConnection(func(w http.ResponseWriter, r *http.Request, account string, binding mcpauth.GrantBinding) {
		setMCPDiaryGrant(w, r, account, binding, grants)
	}))
	mux.HandleFunc("GET "+MCPConnectionCookingGrantPath, withConnection(func(w http.ResponseWriter, r *http.Request, account string, binding mcpauth.GrantBinding) {
		if !readEmptyBody(w, r) {
			return
		}
		enabled, err := grants.RepeatCookingAccess(r.Context(), account, binding)
		if err != nil {
			writeMCPGrantError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, mcpCookingGrantAccess{Enabled: enabled})
	}))
	mux.HandleFunc("PUT "+MCPConnectionCookingGrantPath, withConnection(func(w http.ResponseWriter, r *http.Request, account string, binding mcpauth.GrantBinding) {
		var enabled *bool
		if !readGrantField(w, r, "enabled", &enabled) {
			return
		}
		if enabled == nil {
			invalid(w, "enabled")
			return
		}
		if err := grants.SetRepeatCookingAccess(r.Context(), account, binding, *enabled); err != nil {
			writeMCPGrantError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, mcpCookingGrantAccess{Enabled: *enabled})
	}))
	return noStoreMCPGrantManagement(mux)
}

func setMCPGrant(w http.ResponseWriter, r *http.Request, account string, binding mcpauth.GrantBinding, grants MCPGrantManager) {
	var scopes []string
	if !readGrantField(w, r, "scopes", &scopes) {
		return
	}
	grant, err := grants.Set(r.Context(), account, binding, scopes)
	if err != nil {
		writeMCPGrantError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mcpGrantScopes{Scopes: grant.Scopes})
}

func revokeMCPGrant(w http.ResponseWriter, r *http.Request, account string, binding mcpauth.GrantBinding, grants MCPGrantManager) {
	if r.Body != nil && r.Body != http.NoBody {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
		if len(body) != 0 || err != nil {
			invalid(w, "body")
			return
		}
	}
	if err := grants.Revoke(r.Context(), account, binding); err != nil {
		writeMCPGrantError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func readMCPDiaryGrant(w http.ResponseWriter, r *http.Request, account string, binding mcpauth.GrantBinding, grants mcpDiaryGrantManager) {
	if !readEmptyBody(w, r) {
		return
	}
	access, err := grants.DiaryAccess(r.Context(), account, binding)
	if err != nil {
		writeMCPGrantError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mcpDiaryGrantAccess{Access: access})
}

func setMCPDiaryGrant(w http.ResponseWriter, r *http.Request, account string, binding mcpauth.GrantBinding, grants mcpDiaryGrantManager) {
	var input mcpDiaryGrantAccess
	if !readGrantField(w, r, "access", &input.Access) {
		return
	}
	if err := grants.SetDiaryAccess(r.Context(), account, binding, input.Access); err != nil {
		writeMCPGrantError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, input)
}

func withMCPGrantAccount(sessions sessions, next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r)
		if !ok {
			writeError(w, accounts.ErrUnauthorized)
			return
		}
		account, err := sessions.Authenticate(r.Context(), token)
		if err != nil {
			if errors.Is(err, accounts.ErrUnauthorized) {
				writeError(w, err)
			} else {
				writeMCPGrantError(w, err)
			}
			return
		}
		next(w, r, account)
	}
}

func noStoreMCPGrantManagement(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		handler.ServeHTTP(w, r)
	})
}

func readGrantField(w http.ResponseWriter, r *http.Request, field string, value any) bool {
	// The default struct decoder accepts duplicate and case-insensitive keys.
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		invalid(w, "body")
		return false
	}
	name, err := decoder.Token()
	if err != nil || name != field {
		invalid(w, "body")
		return false
	}
	if err := decoder.Decode(value); err != nil {
		invalid(w, field)
		return false
	}
	closeToken, err := decoder.Token()
	if err != nil || closeToken != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		invalid(w, "body")
		return false
	}
	return true
}

func writeMCPGrantError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, mcpauth.ErrInvalidGrantScopes):
		invalid(w, "scopes")
	case errors.Is(err, mcpauth.ErrInvalidDiaryAccess):
		invalid(w, "access")
	case errors.Is(err, mcpauth.ErrGrantDenied):
		writeJSON(w, http.StatusForbidden, apiError{Code: "access_denied"})
	default:
		writeJSON(w, http.StatusServiceUnavailable, apiError{Code: "storage_unavailable"})
	}
}
