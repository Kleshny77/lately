package httpapi

import (
	"context"
	"net/http"

	"lately/internal/mcpauth"
)

const MCPWeightGrantPath = "/v1/mcp/grant/weight"

type mcpWeightGrantManager interface {
	WeightAccess(context.Context, string, mcpauth.GrantBinding) (bool, error)
	SetWeightAccess(context.Context, string, mcpauth.GrantBinding, bool) error
}

type mcpWeightGrantAccess struct {
	Enabled bool `json:"enabled"`
}

// NewMCPWeightGrantManagementHandler manages weight-reading consent for the configured connection.
func NewMCPWeightGrantManagementHandler(sessions sessions, binding mcpauth.GrantBinding, grants mcpWeightGrantManager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+MCPWeightGrantPath, withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
		if r.URL.RawQuery != "" {
			invalid(w, "query")
			return
		}
		if !readEmptyBody(w, r) {
			return
		}
		enabled, err := grants.WeightAccess(r.Context(), account, binding)
		if err != nil {
			writeMCPGrantError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, mcpWeightGrantAccess{Enabled: enabled})
	}))
	mux.HandleFunc("PUT "+MCPWeightGrantPath, withMCPGrantAccount(sessions, func(w http.ResponseWriter, r *http.Request, account string) {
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
		if err := grants.SetWeightAccess(r.Context(), account, binding, *enabled); err != nil {
			writeMCPGrantError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, mcpWeightGrantAccess{Enabled: *enabled})
	}))
	return noStoreMCPGrantManagement(mux)
}
