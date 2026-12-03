package httpapi

import (
	"context"
	"net/http"

	"lately/internal/mcpauth"
)

const MCPHabitsGrantPath = "/v1/mcp/grant/habits"

type mcpHabitsGrantManager interface {
	HabitsAccess(context.Context, string, mcpauth.GrantBinding) (bool, error)
	SetHabitsAccess(context.Context, string, mcpauth.GrantBinding, bool) error
}

type mcpHabitsGrantAccess struct {
	Enabled bool `json:"enabled"`
}

// NewMCPHabitsGrantManagementHandler manages habits consent for the configured connection.
func NewMCPHabitsGrantManagementHandler(sessions sessions, binding mcpauth.GrantBinding, grants mcpHabitsGrantManager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+MCPHabitsGrantPath, withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
		if r.URL.RawQuery != "" {
			invalid(w, "query")
			return
		}
		if !readEmptyBody(w, r) {
			return
		}
		enabled, err := grants.HabitsAccess(r.Context(), account, binding)
		if err != nil {
			writeMCPGrantError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, mcpHabitsGrantAccess{Enabled: enabled})
	}))
	mux.HandleFunc("PUT "+MCPHabitsGrantPath, withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
		if r.URL.RawQuery != "" {
			invalid(w, "query")
			return
		}
		var enabled *bool
		if !readGrantField(w, r, "enabled", &enabled) {
			return
		}
		if enabled == nil {
			invalid(w, "enabled")
			return
		}
		if err := grants.SetHabitsAccess(r.Context(), account, binding, *enabled); err != nil {
			writeMCPGrantError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, mcpHabitsGrantAccess{Enabled: *enabled})
	}))
	return noStoreMCPGrantManagement(mux)
}
