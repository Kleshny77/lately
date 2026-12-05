package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/healthweight"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestLatestWeightThroughOAuthMCP(t *testing.T) {
	nutritionStore, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	weightStore := healthweight.NewStore(pool)
	if err := weightStore.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const other = "other-account"
	const source = "00000000-0000-0000-0000-000000000001"
	measuredAt := time.Date(2026, 2, 13, 21, 26, 0, 0, time.UTC)
	syncState, err := weightStore.SetSync(ctx, owner, healthweight.SetSyncInput{Enabled: true, SourceID: source})
	if err != nil {
		t.Fatal(err)
	}
	syncState, err = weightStore.Apply(ctx, owner, healthweight.Batch{
		SourceID: source, BaseRevision: syncState.Revision,
		Upserts: []healthweight.Measurement{
			{ID: "00000000-0000-0000-0000-000000000002", MeasuredAt: measuredAt.Add(-time.Hour), Kilograms: 99.87},
			{ID: "00000000-0000-0000-0000-000000000003", MeasuredAt: measuredAt, Kilograms: 73.4645},
			{ID: "00000000-0000-0000-0000-000000000004", MeasuredAt: time.Now().AddDate(1, 0, 0), Kilograms: 70},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := weightStore.SetSync(ctx, owner, healthweight.SetSyncInput{BaseRevision: syncState.Revision}); err != nil {
		t.Fatal(err)
	}
	meal, err := nutritionStore.Create(ctx, owner, "owner-meal", nutrition.CreateMeal{Name: "Test meal", Date: "2026-02-13", Grams: 42})
	if err != nil {
		t.Fatal(err)
	}

	binding := mcpauth.GrantBinding{Issuer: diaryMCPIssuer, Subject: "owner-subject", ClientID: "owner-client", Resource: diaryMCPResource}
	sibling := binding
	sibling.ClientID = "sibling-client"
	foreign := binding
	foreign.Subject, foreign.ClientID = "other-subject", "other-client"
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id)
		VALUES ($1, $2, $3), ($1, $4, $5)`, binding.Issuer, binding.Subject, owner, foreign.Subject, other); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	for _, link := range []struct {
		account string
		binding mcpauth.GrantBinding
	}{{owner, binding}, {owner, sibling}, {other, foreign}} {
		if _, err := grants.Set(ctx, link.account, link.binding, []string{mcpauth.ScopeRead}); err != nil {
			t.Fatal(err)
		}
	}
	if err := grants.SetWeightAccess(ctx, other, foreign, true); err != nil {
		t.Fatal(err)
	}
	principal := func(binding mcpauth.GrantBinding, scopes ...string) mcpauth.Principal {
		return mcpauth.Principal{Issuer: binding.Issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes}
	}
	verifier := oauthReadTestVerifier{
		"both":        principal(binding, mcpauth.ScopeRead, mcpauth.ScopeWeightRead),
		"meals-only":  principal(binding, mcpauth.ScopeRead),
		"weight-only": principal(binding, mcpauth.ScopeWeightRead),
		"sibling":     principal(sibling, mcpauth.ScopeRead, mcpauth.ScopeWeightRead),
		"foreign":     principal(foreign, mcpauth.ScopeWeightRead),
	}
	handler, err := NewOAuthMCPHandlerWithOptions(nutritionStore, binding.Resource, binding.Issuer, verifier, grants,
		OAuthMCPOptions{WeightStore: weightStore})
	if err != nil {
		t.Fatal(err)
	}

	discovery := httptest.NewRecorder()
	handler.ServeHTTP(discovery, httptest.NewRequest(http.MethodGet, "https://mcp.example.test"+MCPOAuthMetadataPath, nil))
	if meta := decode[protectedResourceMetadata](t, discovery, http.StatusOK); !slices.Contains(meta.ScopesSupported, mcpauth.ScopeWeightRead) {
		t.Fatalf("weight scope missing from discovery: %+v", meta)
	}
	checkTools := func(credential string, want ...string) {
		t.Helper()
		reply := decode[diaryMCPReply](t, diaryMCPRequest(t, handler, credential, "tools/list", nil), http.StatusOK)
		var result mcp.ListToolsResult
		if err := json.Unmarshal(reply.Result, &result); err != nil || len(result.Tools) != len(want) {
			t.Fatalf("unexpected tools for %s: %s (%v)", credential, reply.Result, err)
		}
		var names []string
		for _, tool := range result.Tools {
			names = append(names, tool.Name)
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
				t.Fatalf("unexpected annotation: %+v", tool)
			}
		}
		slices.Sort(names)
		slices.Sort(want)
		if !slices.Equal(names, want) {
			t.Fatalf("tools for %s: %v, want %v", credential, names, want)
		}
	}
	call := func(credential string, params any) diaryMCPReply {
		t.Helper()
		return decode[diaryMCPReply](t, diaryMCPRequest(t, handler, credential, "tools/call", params), http.StatusOK)
	}
	weightParams := map[string]any{"name": latestWeightTool, "arguments": struct{}{}}
	checkUnavailable := func(credential string) {
		t.Helper()
		reply := call(credential, weightParams)
		if reply.Error == nil || reply.Error.Code != -32602 || reply.Result != nil {
			t.Fatalf("weight tool unexpectedly available to %s: %+v", credential, reply)
		}
	}
	decodeResult := func(reply diaryMCPReply) mcp.CallToolResult {
		t.Helper()
		var result mcp.CallToolResult
		if err := json.Unmarshal(reply.Result, &result); err != nil || reply.Error != nil {
			t.Fatalf("unexpected tool response: %+v (%v)", reply, err)
		}
		return result
	}
	checkWeight := func(credential string, params any, want *mcpWeightMeasurement) {
		t.Helper()
		result := decodeResult(call(credential, params))
		content, ok := result.StructuredContent.(map[string]any)
		if !ok || result.IsError || len(content) != 1 || len(result.Content) != 1 {
			t.Fatalf("unexpected result: %+v", result)
		}
		latest, present := content["latest"]
		if !present {
			t.Fatal("latest field is missing")
		}
		if want == nil {
			if latest != nil {
				t.Fatalf("empty account returned %+v", latest)
			}
		} else {
			measurement, ok := latest.(map[string]any)
			if !ok || len(measurement) != 2 || measurement["kilograms"] != want.Kilograms {
				t.Fatalf("wrong measurement: %+v", latest)
			}
			at, _ := measurement["measured_at"].(string)
			if timestamp, err := time.Parse(time.RFC3339, at); err != nil || !timestamp.Equal(want.MeasuredAt) {
				t.Fatalf("wrong measurement time: %q, want %s", at, want.MeasuredAt)
			}
		}
		text, ok := result.Content[0].(*mcp.TextContent)
		var textContent map[string]any
		if !ok || json.Unmarshal([]byte(text.Text), &textContent) != nil || !reflect.DeepEqual(textContent, content) {
			t.Fatalf("text content does not match structured result: %+v", result.Content)
		}
	}

	managed := NewMCPWeightGrantManagementHandler(testSessions{account: owner}, binding, grants)
	checkAccess := func(method, body string, want bool) {
		t.Helper()
		response := request(managed, method, MCPWeightGrantPath, "", body)
		if got := decode[mcpWeightGrantAccess](t, response, http.StatusOK); got.Enabled != want || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected weight setting: %+v %v", got, response.Header())
		}
	}
	const enable = `{"enabled":true}`
	const disable = `{"enabled":false}`
	expectUnauthorized(t, requestWithToken(managed, "both", http.MethodPut, MCPWeightGrantPath, "", enable))
	otherManaged := NewMCPWeightGrantManagementHandler(testSessions{account: other}, binding, grants)
	expectStatus(t, request(otherManaged, http.MethodPut, MCPWeightGrantPath, "", enable), http.StatusForbidden)
	checkAccess(http.MethodGet, "", false)
	expectStatus(t, request(managed, http.MethodGet, MCPWeightGrantPath+"?client_id=sibling-client", "", ""), http.StatusBadRequest)
	for _, invalid := range []string{`{"enabled":null}`, `{"enabled":true,"enabled":false}`, `{"enabled":"true"}`, `{"enabled":true,"client_id":"sibling-client"}`} {
		expectStatus(t, request(managed, http.MethodPut, MCPWeightGrantPath, "", invalid), http.StatusBadRequest)
	}

	baseTools := []string{"get_meal", dailyProteinChangeTool, listMealsForDateTool, wakeFoodDayToolName}
	checkTools("both", baseTools...)
	checkUnavailable("both")
	checkAccess(http.MethodPut, enable, true)
	checkAccess(http.MethodGet, "", true)
	checkTools("both", append(slices.Clone(baseTools), latestWeightTool)...)
	checkTools("weight-only", latestWeightTool)
	expected := &mcpWeightMeasurement{Kilograms: 73.4645, MeasuredAt: measuredAt}
	checkWeight("weight-only", weightParams, expected)
	checkWeight("both", map[string]any{"name": latestWeightTool}, expected)
	checkWeight("foreign", weightParams, nil)
	for _, credential := range []string{"sibling", "meals-only"} {
		checkTools(credential, baseTools...)
		checkUnavailable(credential)
	}
	for _, args := range []string{`null`, `[]`, `{"account_id":"other-account"}`, `{"date":"2026-02-13"}`} {
		result := decodeResult(call("both", map[string]any{"name": latestWeightTool, "arguments": json.RawMessage(args)}))
		expectMCPToolError(t, &result, apiError{Code: "invalid_request", Field: "arguments"})
	}
	checkAccess(http.MethodPut, disable, false)
	checkTools("both", baseTools...)
	checkUnavailable("both")
	expectStatus(t, diaryMCPRequest(t, handler, "weight-only", "tools/call", weightParams), http.StatusForbidden)
	mealResult := decodeResult(call("both", map[string]any{"name": "get_meal", "arguments": map[string]any{"meal_id": meal.ID}}))
	if mealResult.IsError || mealResult.StructuredContent == nil {
		t.Fatal("revoking weight blocked the meal tool")
	}
	if err := grants.Revoke(ctx, owner, binding); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, request(managed, http.MethodPut, MCPWeightGrantPath, "", enable), http.StatusForbidden)
	expectStatus(t, diaryMCPRequest(t, handler, "both", "tools/call", weightParams), http.StatusUnauthorized)
}
