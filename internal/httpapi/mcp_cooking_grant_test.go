package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"testing"

	"lately/internal/mcpauth"
)

func TestMCPRepeatCookingGrantIsSeparateAndConnectionScoped(t *testing.T) {
	_, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const ownerID = "cooking-owner"
	const otherID = "other-cooking-owner"
	first := mcpauth.GrantBinding{
		Issuer: "https://identity.example.test", Subject: "cooking-subject",
		ClientID: "cooking-chat", Resource: "https://api.example.test/mcp",
	}
	second := first
	second.ClientID = "preview+chat"
	if _, err := pool.Exec(ctx, `INSERT INTO accounts (id) VALUES ('cooking-owner'), ('other-cooking-owner')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1, $2, $3)`, first.Issuer, first.Subject, ownerID); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	bindings := map[string]mcpauth.GrantBinding{first.ClientID: first, second.ClientID: second}
	management := NewMCPConnectionManagementHandler(testSessions{account: ownerID}, bindings, grants)
	foreign := NewMCPConnectionManagementHandler(testSessions{account: otherID}, bindings, grants)
	path := func(binding mcpauth.GrantBinding) string {
		return MCPConnectionCookingGrantPath + "?client_id=" + url.QueryEscape(binding.ClientID)
	}
	assertActive := func(binding mcpauth.GrantBinding, want bool) {
		t.Helper()
		response := request(management, http.MethodGet, path(binding), "", "")
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cooking grant response can be cached")
		}
		if got := decode[mcpCookingGrantAccess](t, response, http.StatusOK); got.Enabled != want {
			t.Fatalf("cooking grant for %s: got %+v, want %t", binding.ClientID, got, want)
		}
	}
	assertResolved := func(binding mcpauth.GrantBinding, scopes []string, want bool) {
		t.Helper()
		principal := mcpauth.Principal{Issuer: binding.Issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes}
		grant, err := grants.Resolve(ctx, binding.Resource, principal)
		if err != nil || grant.AccountID != ownerID || grant.CanRepeatCooking != want {
			t.Fatalf("resolved cooking grant for %s: %+v, %v, want %t", binding.ClientID, grant, err, want)
		}
	}

	const enable = `{"enabled":true}`
	const disable = `{"enabled":false}`
	read := []string{mcpauth.ScopeRead}
	readAndStock := []string{mcpauth.ScopeRead, mcpauth.ScopeInventoryWrite}
	expectStatus(t, requestWithToken(management, "", http.MethodPut, path(first), "", enable), http.StatusUnauthorized)
	expectStatus(t, request(management, http.MethodPut, path(first), "", enable), http.StatusForbidden)
	for _, binding := range []mcpauth.GrantBinding{first, second} {
		if _, err := grants.Set(ctx, ownerID, binding, readAndStock); err != nil {
			t.Fatal(err)
		}
		assertActive(binding, false)
		assertResolved(binding, readAndStock, false)
	}
	expectStatus(t, request(foreign, http.MethodPut, path(first), "", enable), http.StatusForbidden)
	expectStatus(t, request(management, http.MethodPut, path(first), "", `{"enabled":null}`), http.StatusBadRequest)
	expectStatus(t, request(management, http.MethodPut, path(first)+"&client_id=other", "", enable), http.StatusBadRequest)
	expectStatus(t, request(management, http.MethodPut, path(first), "", enable), http.StatusOK)
	assertActive(first, true)
	assertResolved(first, readAndStock, true)
	assertResolved(first, read, false)
	assertActive(second, false)
	assertResolved(second, readAndStock, false)

	expectStatus(t, request(management, http.MethodPut, path(first), "", disable), http.StatusOK)
	assertResolved(first, readAndStock, false)
	expectStatus(t, request(management, http.MethodPut, path(first), "", enable), http.StatusOK)
	if _, err := grants.Set(ctx, ownerID, first, read); err != nil {
		t.Fatal(err)
	}
	assertActive(first, false)
	assertResolved(first, readAndStock, false)
	expectStatus(t, request(management, http.MethodPut, path(first), "", enable), http.StatusForbidden)
	if err := grants.Revoke(ctx, ownerID, first); err != nil {
		t.Fatal(err)
	}
	if _, err := grants.RepeatCookingAccess(ctx, ownerID, first); !errors.Is(err, mcpauth.ErrGrantDenied) {
		t.Fatalf("revoked grant was readable: %v", err)
	}
}
