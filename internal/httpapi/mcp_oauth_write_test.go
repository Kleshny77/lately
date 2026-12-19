package httpapi

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"lately/internal/accounts"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCorrectMealPortionThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const (
		resource = "https://mcp.example.test/mcp"
		issuer   = "https://auth.example.test/realms/pilot"
		pilot    = "other-account"
		write    = "correct_meal_portion"
		read     = "get_meal"
	)
	binding := mcpauth.GrantBinding{
		Issuer: issuer, Subject: "portion-owner", ClientID: "portion-client", Resource: resource,
	}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id)
		VALUES ($1, $2, $3)`, issuer, binding.Subject, pilot); err != nil {
		t.Fatal(err)
	}
	firstParty, err := accounts.NewDevVerifier("synthetic-development-key")
	if err != nil {
		t.Fatal(err)
	}
	sessions := accounts.NewService(pool, firstParty, pilot)
	session, err := sessions.Login(ctx, "synthetic-development-key")
	if err != nil {
		t.Fatal(err)
	}
	rest := NewHandler(store, sessions)
	token := session.AccessToken
	meal := decode[nutrition.Meal](t, requestWithToken(rest, token, http.MethodPost, "/v1/meals", "create-oauth-meal", create), http.StatusCreated)
	foreign, err := store.Create(ctx, owner, "create-oauth-foreign", nutrition.CreateMeal{
		Name: "Чужая тестовая запись", Date: "2026-11-24", Grams: 200,
	})
	if err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	allScopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite}
	readScope := []string{mcpauth.ScopeRead}
	if _, err := grants.Set(ctx, pilot, binding, allScopes); err != nil {
		t.Fatal(err)
	}
	scopeCredentials := oauthReadTestVerifier{
		"synthetic-both":  {Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: allScopes},
		"synthetic-read":  {Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: readScope},
		"synthetic-write": {Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: []string{mcpauth.ScopeWrite}},
	}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, scopeCredentials, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	connect := func(credential string) *mcp.ClientSession {
		t.Helper()
		client, err := mealMCPClient(ctx, server.URL+"/mcp", credential)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	assertTools := func(client *mcp.ClientSession, want ...string) {
		t.Helper()
		tools, err := client.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(tools.Tools))
		for _, tool := range tools.Tools {
			names = append(names, tool.Name)
		}
		sort.Strings(names)
		if !reflect.DeepEqual(names, want) {
			t.Fatalf("tools = %v, want %v", names, want)
		}
	}

	both := connect("synthetic-both")
	readOnly := connect("synthetic-read")
	writeOnly := connect("synthetic-write")
	assertTools(both, write, dailyProteinChangeTool, wakeFoodDayToolName, read, listMealsForDateTool, recordPieceMealTool, repeatMealTool)
	assertTools(readOnly, dailyProteinChangeTool, wakeFoodDayToolName, read, listMealsForDateTool)
	assertTools(writeOnly, write, recordPieceMealTool)

	const operation = "oauth-correct-portion"
	path := "/v1/meals/" + meal.ID
	lookup := map[string]any{"meal_id": meal.ID}
	args := correctionArguments(meal.ID, 28, meal.Revision, operation)
	expectMCPToolUnavailable(t, readOnly, write, args)
	expectMCPToolUnavailable(t, writeOnly, read, lookup)
	expectMCPToolError(t, callMCPTool(t, both, write, correctionArguments(foreign.ID, 28, foreign.Revision, "oauth-foreign")), apiError{Code: "meal_not_found"})

	corrected := callMCPTool(t, writeOnly, write, args)
	updatedResponse := requestWithToken(rest, token, http.MethodGet, path, "", "")
	updated := decode[nutrition.Meal](t, updatedResponse, http.StatusOK)
	want := decode[map[string]any](t, updatedResponse, http.StatusOK)
	if corrected.IsError || !reflect.DeepEqual(corrected.StructuredContent, want) ||
		updated.Grams != 28 || updated.Revision != meal.Revision+1 ||
		updated.ProteinMg == nil || *updated.ProteinMg != 3500 {
		t.Fatalf("MCP correction %+v, REST meal %+v", corrected, updated)
	}
	replayed := decode[map[string]any](t, requestWithToken(rest, token, http.MethodPatch, path+"/portion", operation, `{"revision":1,"grams":28}`), http.StatusOK)
	if !reflect.DeepEqual(replayed, want) {
		t.Fatalf("REST retry returned %+v, want %+v", replayed, want)
	}
	mcpReplay := callMCPTool(t, both, write, args)
	if mcpReplay.IsError || !reflect.DeepEqual(mcpReplay.StructuredContent, want) {
		t.Fatalf("MCP retry returned %+v, want %+v", mcpReplay, want)
	}
	expectMCPToolError(t, callMCPTool(t, both, write, correctionArguments(meal.ID, 44, meal.Revision, "oauth-stale")), apiError{
		Code: "revision_conflict", Current: &updated,
	})

	if _, err := grants.Set(ctx, pilot, binding, readScope); err != nil {
		t.Fatal(err)
	}
	assertTools(both, dailyProteinChangeTool, wakeFoodDayToolName, read, listMealsForDateTool)
	expectMCPToolUnavailable(t, both, write, correctionArguments(meal.ID, 42, updated.Revision, "oauth-narrowed"))
	visible := callMCPTool(t, both, read, lookup)
	if visible.IsError || !reflect.DeepEqual(visible.StructuredContent, want) {
		t.Fatalf("read after narrowing returned %+v, want %+v", visible, want)
	}
	if err := grants.Revoke(ctx, pilot, binding); err != nil {
		t.Fatal(err)
	}
	rpc := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"correct_meal_portion","arguments":{"meal_id":"` + meal.ID + `","revision":2,"grams":42,"idempotency_key":"oauth-revoked"}}}`
	req := httptest.NewRequest(http.MethodPost, resource, strings.NewReader(rpc))
	req.Header.Set("Authorization", "Bearer synthetic-both")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusUnauthorized || response.Body.String() != "{\"code\":\"invalid_token\"}\n" {
		t.Fatalf("revoked write got status %d, body %q", response.Code, response.Body.String())
	}
	revisions := decode[[]nutrition.Meal](t, requestWithToken(rest, token, http.MethodGet, path+"/revisions", "", ""), http.StatusOK)
	if !reflect.DeepEqual(revisions, []nutrition.Meal{meal, updated}) {
		t.Fatalf("expected exactly one correction, got revisions %+v", revisions)
	}
	if kept, err := store.Meal(ctx, owner, foreign.ID); err != nil || !reflect.DeepEqual(kept, foreign) {
		t.Fatalf("foreign meal changed: %+v (%v)", kept, err)
	}
}
