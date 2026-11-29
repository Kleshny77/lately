package httpapi

import (
	"context"
	"crypto/sha256"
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

func TestMCPDiaryGrantManagement(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	sessions := accounts.NewService(pool, testIdentityProvider{}, "")
	binding := mcpauth.GrantBinding{Issuer: "https://identity.example.test", Subject: "diary-owner",
		ClientID: "diary-client", Resource: "https://mcp.example.test/mcp"}
	grants := mcpauth.NewGrantStore(pool)
	mux := http.NewServeMux()
	application := NewHandler(store, sessions)
	mux.Handle("/", application)
	mux.Handle(MCPGrantPath, NewMCPGrantManagementHandler(sessions, binding, grants))
	mux.Handle(MCPDiaryGrantPath, NewMCPDiaryGrantManagementHandler(sessions, binding, grants))
	owner := decode[accounts.IssuedSession](t, exchange(t, mux, binding.Subject, challengeForTest(t, mux).Nonce), http.StatusCreated)
	other := decode[accounts.IssuedSession](t, exchange(t, mux, "other-owner", challengeForTest(t, mux).Nonce), http.StatusCreated)
	read := func(token string) *httptest.ResponseRecorder {
		t.Helper()
		response := requestWithToken(mux, token, http.MethodGet, MCPDiaryGrantPath, "", "")
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("diary grant response cached")
		}
		return response
	}
	readDenied := func(response *httptest.ResponseRecorder) {
		t.Helper()
		if got := decode[apiError](t, response, http.StatusForbidden); got != (apiError{Code: "access_denied"}) {
			t.Fatalf("unexpected access denial: %+v", got)
		}
	}
	const events = `{"access":"events"}`
	update := func(token, body string) *httptest.ResponseRecorder {
		response := requestWithToken(mux, token, http.MethodPut, MCPDiaryGrantPath, "", body)
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("diary grant response cached")
		}
		return response
	}
	denied := func(session string) {
		t.Helper()
		if got := decode[apiError](t, update(session, events), http.StatusForbidden); got != (apiError{Code: "access_denied"}) {
			t.Fatalf("unexpected access denial: %+v", got)
		}
	}
	expectUnauthorized(t, update("", "{"))
	expectUnauthorized(t, update("synthetic-mcp-token", events))
	denied(owner.AccessToken)
	expectUnauthorized(t, read(""))
	expectUnauthorized(t, read("synthetic-mcp-token"))
	expectStatus(t, requestWithToken(application, owner.AccessToken, http.MethodGet, MCPDiaryGrantPath, "", ""), http.StatusNotFound)
	readDenied(read(owner.AccessToken))

	expectStatus(t, requestWithToken(mux, owner.AccessToken, http.MethodPut, MCPGrantPath, "", `{"scopes":["meals:read"]}`), http.StatusOK)
	denied(other.AccessToken)
	readDenied(read(other.AccessToken))
	if got := decode[mcpDiaryGrantAccess](t, read(owner.AccessToken), http.StatusOK); got.Access != mcpauth.DiaryAccessOff {
		t.Fatalf("new grant is not off: %+v", got)
	}
	otherResource := binding
	otherResource.Resource = "https://different-resource.example.test/mcp"
	readDenied(requestWithToken(NewMCPDiaryGrantManagementHandler(sessions, otherResource, grants), owner.AccessToken, http.MethodGet, MCPDiaryGrantPath, "", ""))
	for _, test := range []struct{ path, body, field string }{
		{MCPDiaryGrantPath + "?account_id=other", "", "query"},
		{MCPDiaryGrantPath, `{"access":"off"}`, "body"},
	} {
		response := requestWithToken(mux, owner.AccessToken, http.MethodGet, test.path, "", test.body)
		if got := decode[apiError](t, response, http.StatusBadRequest); got != (apiError{Code: "invalid_request", Field: test.field}) {
			t.Fatalf("unexpected GET validation: %+v", got)
		}
	}
	for _, test := range []struct{ field, body string }{
		{"body", `{}`},
		{"body", `{"Access":"events"}`},
		{"body", `{"access":"events","access":"off"}`},
		{"body", `{"access":"events","account_id":"other","client_id":"other","resource":"other"}`},
		{"body", events + ` {}`},
		{"body", events + strings.Repeat(" ", 1025-len(events))},
		{"access", `{"access":"invalid"}`},
		{"access", `{"access":null}`},
		{"access", `{"access":1}`},
	} {
		got := decode[apiError](t, update(owner.AccessToken, test.body), http.StatusBadRequest)
		if got != (apiError{Code: "invalid_request", Field: test.field}) {
			t.Fatalf("unexpected response for test body %q: %+v", test.body, got)
		}
	}
	for _, access := range []mcpauth.DiaryAccess{mcpauth.DiaryAccessEvents, mcpauth.DiaryAccessTranscript, mcpauth.DiaryAccessOff} {
		body := `{"access":"` + string(access) + `"}`
		response := update(owner.AccessToken, body+strings.Repeat(" ", 1024-len(body)))
		if got := decode[mcpDiaryGrantAccess](t, response, http.StatusOK); got.Access != access || response.Body.String() != body+"\n" {
			t.Fatalf("unexpected diary grant response: %+v", got)
		}
		if got := decode[mcpDiaryGrantAccess](t, read(owner.AccessToken), http.StatusOK); got.Access != access {
			t.Fatalf("unexpected saved diary access: %+v", got)
		}
	}

	grantState := func() (string, string) {
		t.Helper()
		var transaction, row string
		err := pool.QueryRow(t.Context(), `SELECT xmin::text, to_jsonb(g)::text FROM mcp_grants g WHERE account_id=$1`,
			owner.AccountID).Scan(&transaction, &row)
		if err != nil {
			t.Fatal(err)
		}
		return transaction, row
	}
	transaction, row := grantState()
	expectStatus(t, read(owner.AccessToken), http.StatusOK)
	if afterTransaction, afterRow := grantState(); afterTransaction != transaction || afterRow != row {
		t.Fatal("reading the grant changed the stored row")
	}
	expired := decode[accounts.IssuedSession](t, exchange(t, mux, binding.Subject, challengeForTest(t, mux).Nonce), http.StatusCreated)
	tokenHash := sha256.Sum256([]byte(expired.AccessToken))
	if _, err := pool.Exec(t.Context(), `UPDATE account_sessions SET issued_at=now()-interval '2 minutes',
		expires_at=now()-interval '1 minute' WHERE token_hash=$1`, tokenHash[:]); err != nil {
		t.Fatal(err)
	}
	expectUnauthorized(t, read(expired.AccessToken))

	expectStatus(t, requestWithToken(mux, owner.AccessToken, http.MethodDelete, MCPGrantPath, "", ""), http.StatusNoContent)
	denied(owner.AccessToken)
	readDenied(read(owner.AccessToken))
	expectStatus(t, requestWithToken(mux, owner.AccessToken, http.MethodDelete, logoutPath, "", ""), http.StatusNoContent)
	expectUnauthorized(t, update(owner.AccessToken, events))
	expectUnauthorized(t, read(owner.AccessToken))
}
