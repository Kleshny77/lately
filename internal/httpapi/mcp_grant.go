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

const MCPGrantPath = "/v1/mcp/grant"

type MCPGrantManager interface {
	Set(context.Context, string, mcpauth.GrantBinding, []string) (mcpauth.Grant, error)
	Revoke(context.Context, string, mcpauth.GrantBinding) error
}

type mcpGrantScopes struct {
	Scopes []string `json:"scopes"`
}

// NewMCPGrantManagementHandler serves the configured grant using first-party sessions.
func NewMCPGrantManagementHandler(sessions sessions, binding mcpauth.GrantBinding, grants MCPGrantManager) http.Handler {
	withAccount := func(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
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

	mux := http.NewServeMux()
	mux.HandleFunc("PUT "+MCPGrantPath, withAccount(func(w http.ResponseWriter, r *http.Request, account string) {
		scopes, ok := readMCPGrantScopes(w, r)
		if !ok {
			return
		}
		grant, err := grants.Set(r.Context(), account, binding, scopes)
		if err != nil {
			writeMCPGrantError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, mcpGrantScopes{Scopes: grant.Scopes})
	}))
	mux.HandleFunc("DELETE "+MCPGrantPath, withAccount(func(w http.ResponseWriter, r *http.Request, account string) {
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
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

func readMCPGrantScopes(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	// The only permitted member is one exact "scopes" key. The default
	// struct decoder accepts duplicate and case-insensitive keys.
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		invalid(w, "body")
		return nil, false
	}
	name, err := decoder.Token()
	if err != nil || name != "scopes" {
		invalid(w, "body")
		return nil, false
	}
	var scopes []string
	if err := decoder.Decode(&scopes); err != nil {
		invalid(w, "scopes")
		return nil, false
	}
	closeToken, err := decoder.Token()
	if err != nil || closeToken != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		invalid(w, "body")
		return nil, false
	}
	return scopes, true
}

func writeMCPGrantError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, mcpauth.ErrInvalidGrantScopes):
		invalid(w, "scopes")
	case errors.Is(err, mcpauth.ErrGrantDenied):
		writeJSON(w, http.StatusForbidden, apiError{Code: "access_denied"})
	default:
		writeJSON(w, http.StatusServiceUnavailable, apiError{Code: "storage_unavailable"})
	}
}
