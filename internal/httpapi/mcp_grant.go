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
	MCPGrantPath      = "/v1/mcp/grant"
	MCPDiaryGrantPath = "/v1/mcp/grant/diary"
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

// NewMCPGrantManagementHandler serves the configured grant using first-party sessions.
func NewMCPGrantManagementHandler(sessions sessions, binding mcpauth.GrantBinding, grants MCPGrantManager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT "+MCPGrantPath, withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
		var scopes []string
		if !readMCPGrantField(w, r, "scopes", &scopes) {
			return
		}
		grant, err := grants.Set(r.Context(), account, binding, scopes)
		if err != nil {
			writeMCPGrantError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, mcpGrantScopes{Scopes: grant.Scopes})
	}))
	mux.HandleFunc("DELETE "+MCPGrantPath, withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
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
		if !readEmptyBody(w, r) {
			return
		}
		access, err := grants.DiaryAccess(r.Context(), account, binding)
		if err != nil {
			writeMCPGrantError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, mcpDiaryGrantAccess{Access: access})
	}))
	mux.HandleFunc("PUT "+MCPDiaryGrantPath, withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
		var input mcpDiaryGrantAccess
		if !readMCPGrantField(w, r, "access", &input.Access) {
			return
		}
		if err := grants.SetDiaryAccess(r.Context(), account, binding, input.Access); err != nil {
			writeMCPGrantError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, input)
	}))
	return noStoreMCPGrantManagement(mux)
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

func readMCPGrantField(w http.ResponseWriter, r *http.Request, field string, value any) bool {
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
