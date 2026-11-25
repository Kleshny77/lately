package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"lately/internal/accounts"
	"lately/internal/mcpauth"
)

type grantSessionStub struct{ sessions }

func (grantSessionStub) Authenticate(_ context.Context, token string) (string, error) {
	switch token {
	case "synthetic-owner-session":
		return "private-owner-account", nil
	case "synthetic-other-session":
		return "private-other-account", nil
	case "synthetic-db-error":
		return "", errors.New("private session storage diagnostic")
	default:
		return "", accounts.ErrUnauthorized
	}
}

type grantManagerStub struct {
	binding     mcpauth.GrantBinding
	account     string
	scopes      []string
	setOK       bool
	revokeOK    bool
	backendFail bool
}

func (s *grantManagerStub) Set(_ context.Context, account string, binding mcpauth.GrantBinding, scopes []string) (mcpauth.Grant, error) {
	s.account, s.binding, s.scopes = account, binding, scopes
	if s.backendFail {
		return mcpauth.Grant{}, errors.New("private grant storage diagnostic")
	}
	if account != "private-owner-account" {
		return mcpauth.Grant{}, mcpauth.ErrGrantDenied
	}
	if !reflect.DeepEqual(scopes, []string{mcpauth.ScopeRead}) {
		return mcpauth.Grant{}, mcpauth.ErrInvalidGrantScopes
	}
	s.setOK = true
	return mcpauth.Grant{AccountID: account, Scopes: scopes}, nil
}

func (s *grantManagerStub) Revoke(_ context.Context, account string, binding mcpauth.GrantBinding) error {
	s.account, s.binding = account, binding
	if account != "private-owner-account" {
		return mcpauth.ErrGrantDenied
	}
	s.revokeOK = true
	return nil
}

func TestMCPGrantManagement(t *testing.T) {
	binding := mcpauth.GrantBinding{
		Issuer: "https://auth.example.test/realms/pilot", Subject: "synthetic-owner",
		ClientID: "synthetic-client", Resource: "https://mcp.example.test/mcp",
	}
	const owner = "Bearer synthetic-owner-session"
	const other = "Bearer synthetic-other-session"
	const scopeRead = `{"scopes":["meals:read"]}`
	for _, tt := range []struct {
		name, method, authorization, input, response, account string
		status                                                int
		setOK, revokeOK, backendFail                          bool
	}{
		{name: "owner issues", method: http.MethodPut, authorization: owner, input: scopeRead,
			response: scopeRead + "\n", status: http.StatusOK, account: "private-owner-account", setOK: true},
		{name: "owner revokes", method: http.MethodDelete, authorization: owner,
			status: http.StatusNoContent, account: "private-owner-account", revokeOK: true},
		{name: "other session cannot issue", method: http.MethodPut, authorization: other, input: scopeRead,
			response: "{\"code\":\"access_denied\"}\n", status: http.StatusForbidden, account: "private-other-account"},
		{name: "other session cannot revoke", method: http.MethodDelete, authorization: other,
			response: "{\"code\":\"access_denied\"}\n", status: http.StatusForbidden, account: "private-other-account"},
		{name: "MCP token cannot administer", method: http.MethodPut, authorization: "Bearer synthetic-mcp-token", input: scopeRead,
			response: "{\"code\":\"unauthorized\"}\n", status: http.StatusUnauthorized},
		{name: "session required", method: http.MethodDelete,
			response: "{\"code\":\"unauthorized\"}\n", status: http.StatusUnauthorized},
		{name: "scope body cannot select account", method: http.MethodPut, authorization: owner,
			input:    `{"scopes":["meals:read"],"account_id":"private-other-account"}`,
			response: "{\"code\":\"invalid_request\",\"field\":\"body\"}\n", status: http.StatusBadRequest},
		{name: "revoke cannot select an identity", method: http.MethodDelete, authorization: owner,
			input:    `{"subject":"synthetic-other"}`,
			response: "{\"code\":\"invalid_request\",\"field\":\"body\"}\n", status: http.StatusBadRequest},
		{name: "duplicate property rejected", method: http.MethodPut, authorization: owner,
			input:    `{"scopes":["meals:read"],"scopes":["meals:write"]}`,
			response: "{\"code\":\"invalid_request\",\"field\":\"body\"}\n", status: http.StatusBadRequest},
		{name: "unsupported scope rejected", method: http.MethodPut, authorization: owner, input: `{"scopes":["admin"]}`,
			response: "{\"code\":\"invalid_request\",\"field\":\"scopes\"}\n",
			status:   http.StatusBadRequest, account: "private-owner-account"},
		{name: "grant storage fails closed", method: http.MethodPut, authorization: owner, input: scopeRead,
			response: "{\"code\":\"storage_unavailable\"}\n", status: http.StatusServiceUnavailable,
			account: "private-owner-account", backendFail: true},
		{name: "session storage fails closed", method: http.MethodPut, authorization: "Bearer synthetic-db-error", input: scopeRead,
			response: "{\"code\":\"storage_unavailable\"}\n", status: http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			manager := &grantManagerStub{backendFail: tt.backendFail}
			handler := NewMCPGrantManagementHandler(grantSessionStub{}, binding, manager)
			request := httptest.NewRequest(tt.method, MCPGrantPath, strings.NewReader(tt.input))
			if tt.authorization != "" {
				request.Header.Set("Authorization", tt.authorization)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != tt.status || response.Body.String() != tt.response ||
				response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected response: %d, %q, %v", response.Code, response.Body.String(), response.Header())
			}
			if tt.status == http.StatusUnauthorized && response.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatal("missing first-party challenge")
			}
			if manager.account != tt.account || manager.setOK != tt.setOK || manager.revokeOK != tt.revokeOK ||
				(tt.account != "" && manager.binding != binding) {
				t.Fatalf("unexpected grant store call: %+v", manager)
			}
		})
	}
}
