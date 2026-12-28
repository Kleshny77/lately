package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

type oauthReadTestVerifier map[string]mcpauth.Principal

func (v oauthReadTestVerifier) Verify(_ context.Context, token string) (mcpauth.Principal, error) {
	principal, ok := v[token]
	if !ok {
		return mcpauth.Principal{}, mcpauth.ErrInvalidToken
	}
	return principal, nil
}

func TestReadOneMealThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const (
		resource = "https://mcp.example.test/mcp"
		issuer   = "https://auth.example.test/realms/pilot"
		pilot    = "other-account"
		read     = "synthetic-oauth-read"
		write    = "synthetic-oauth-write"
		foreign  = "synthetic-oauth-foreign"
	)
	binding := mcpauth.GrantBinding{
		Issuer: issuer, Subject: "pilot-subject", ClientID: "pilot-client", Resource: resource,
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO account_identities (issuer, subject, account_id)
		VALUES ($1, $2, $3), ($1, $4, $5)`,
		issuer, binding.Subject, pilot, "foreign-subject", owner,
	); err != nil {
		t.Fatal(err)
	}
	meal, err := store.Create(ctx, pilot, "create-pilot-meal", nutrition.CreateMeal{
		Name: "Тестовая гречка", Date: "2026-11-24", Grams: 180,
	})
	if err != nil {
		t.Fatal(err)
	}
	foreignMeal, err := store.Create(ctx, owner, "create-foreign-meal", nutrition.CreateMeal{
		Name: "Чужая тестовая запись", Date: "2026-11-24", Grams: 240,
	})
	if err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	mixedScopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite}
	readScope := []string{mcpauth.ScopeRead}
	writeScope := []string{mcpauth.ScopeWrite}
	if _, err := grants.Set(ctx, pilot, binding, mixedScopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{
		read:    {Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: readScope},
		write:   {Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: writeScope},
		foreign: {Issuer: issuer, Subject: "foreign-subject", ClientID: binding.ClientID, Scopes: mixedScopes},
	}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	endpoint := server.URL + "/mcp"
	client, err := mealMCPClient(ctx, endpoint, read)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	list, err := client.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 4 || list.Tools[0].Name != dailyProteinChangeTool || list.Tools[1].Name != wakeFoodDayToolName ||
		list.Tools[2].Name != "get_meal" || list.Tools[3].Name != listMealsForDateTool ||
		list.Tools[0].Annotations == nil || !list.Tools[0].Annotations.ReadOnlyHint ||
		list.Tools[1].Annotations == nil || !list.Tools[1].Annotations.ReadOnlyHint ||
		list.Tools[2].Annotations == nil || !list.Tools[2].Annotations.ReadOnlyHint ||
		list.Tools[3].Annotations == nil || !list.Tools[3].Annotations.ReadOnlyHint {
		t.Fatalf("unexpected tools: %+v", list.Tools)
	}
	args := map[string]any{"meal_id": meal.ID}
	result := callMCPTool(t, client, "get_meal", args)
	body, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var got nutrition.Meal
	if err := json.Unmarshal(body, &got); err != nil || result.IsError || !reflect.DeepEqual(got, meal) {
		t.Fatalf("get_meal produced %+v for account %q, want %+v (%v)", result, pilot, meal, err)
	}
	missing := callMCPTool(t, client, "get_meal", map[string]any{"meal_id": "00000000-0000-0000-0000-000000000001"})
	if !missing.IsError || missing.StructuredContent != nil ||
		!reflect.DeepEqual(missing, callMCPTool(t, client, "get_meal", map[string]any{"meal_id": foreignMeal.ID})) {
		t.Fatal("foreign and missing records must return the same error")
	}
	expectMCPToolUnavailable(t, client, "get_meal", map[string]any{"meal_id": meal.ID, "account_id": owner})
	expectMCPToolUnavailable(t, client, "correct_meal_portion", correctionArguments(meal.ID, 170, meal.Revision, "oauth-read-only"))

	if foreignClient, err := mealMCPClient(ctx, endpoint, foreign); err == nil {
		_ = foreignClient.Close()
		t.Fatal("foreign OAuth subject borrowed the owner's grant")
	}

	writeClient, err := mealMCPClient(ctx, endpoint, write)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writeClient.Close() })
	list, err = writeClient.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 2 || list.Tools[0].Name != "correct_meal_portion" || list.Tools[1].Name != recordPieceMealTool {
		t.Fatalf("unexpected write-only tools: %+v", list.Tools)
	}
	expectMCPToolUnavailable(t, writeClient, "get_meal", args)

	if _, err := grants.Set(ctx, pilot, binding, writeScope); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListTools(ctx, nil); err == nil {
		t.Fatal("existing read-only client kept access after narrowing the grant to write-only")
	}
	expectMCPToolUnavailable(t, client, "get_meal", args)
	if err := grants.Revoke(ctx, pilot, binding); err != nil {
		t.Fatal(err)
	}

	bodyJSON := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_meal","arguments":{"meal_id":"` + meal.ID + `"}}}`
	req := httptest.NewRequest(http.MethodPost, resource, strings.NewReader(bodyJSON))
	req.Header.Set("Authorization", "Bearer "+read)
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusUnauthorized || response.Body.String() != "{\"code\":\"invalid_token\"}\n" {
		t.Fatalf("revoked credential got status %d, body %q", response.Code, response.Body.String())
	}
	if kept, err := store.Meal(ctx, pilot, meal.ID); err != nil || !reflect.DeepEqual(kept, meal) {
		t.Fatalf("MCP calls changed the record: %+v (%v)", kept, err)
	}
}
