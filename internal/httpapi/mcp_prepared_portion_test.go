package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

const preparedCorrectionTool = "correct_prepared_meal_portion"

func preparedCorrectionArgs(mealID string, revision, numerator, denominator int64, operation string) map[string]any {
	return map[string]any{
		"meal_id": mealID, "revision": revision, "basis": "whole", "idempotency_key": operation,
		"fraction": map[string]any{"numerator": numerator, "denominator": denominator},
	}
}

func findPreparedCorrectionTool(t *testing.T, client *mcp.ClientSession) *mcp.Tool {
	t.Helper()
	list, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		if tool.Name == preparedCorrectionTool {
			return tool
		}
	}
	return nil
}

func TestCorrectPreparedMealPortionMCPSchema(t *testing.T) {
	handler := newMealMCPTransport(nil, func(context.Context) string { return owner }, false, true, true, "")
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(t.Context(), server.URL, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	tool := findPreparedCorrectionTool(t, client)
	if tool == nil {
		t.Fatal("prepared portion correction is missing")
	}
	rawSchema, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(rawSchema, &schema); err != nil {
		t.Fatal(err)
	}
	basis := schema.Properties["basis"]
	if basis == nil || !reflect.DeepEqual(basis.Enum, []any{"whole"}) ||
		slices.Contains(schema.Required, "basis") || slices.Contains(schema.Required, "fraction") || slices.Contains(schema.Required, "grams") ||
		len(schema.OneOf) != 2 || !slices.Equal(schema.OneOf[0].Required, []string{"basis", "fraction"}) ||
		!slices.Equal(schema.OneOf[1].Required, []string{"grams"}) {
		t.Fatalf("the tool must accept either whole batch fraction or grams: %s", rawSchema)
	}
	fraction := schema.Properties["fraction"]
	for _, test := range []struct {
		name   string
		number *jsonschema.Schema
		max    float64
	}{
		{"revision", schema.Properties["revision"], maxMCPSafeInteger - 1},
		{"grams", schema.Properties["grams"], 100000},
		{"numerator", fraction.Properties["numerator"], maxMCPSafeInteger},
		{"denominator", fraction.Properties["denominator"], maxMCPSafeInteger},
	} {
		if number := test.number; number == nil || number.Type != "integer" || number.Minimum == nil || *number.Minimum != 1 ||
			number.Maximum == nil || *number.Maximum != test.max {
			t.Fatalf("invalid schema for %s: %s", test.name, rawSchema)
		}
	}

	valid := func() map[string]any {
		return preparedCorrectionArgs("00000000-0000-0000-0000-000000000001", 1, 1, 3, "safe-correction")
	}
	for _, test := range []struct {
		name  string
		field string
		value any
	}{
		{"fraction of remaining stock", "basis", "remaining"},
		{"missing explicit basis", "basis", nil},
		{"unsafe revision", "revision", maxMCPSafeInteger},
		{"mixed grams and fraction", "grams", 10},
		{"unsafe denominator", "fraction", map[string]any{"numerator": 1, "denominator": maxMCPSafeInteger + 1}},
		{"unknown fraction key", "fraction", map[string]any{"numerator": 1, "denominator": 3, "basis": "whole"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := valid()
			if test.value == nil {
				delete(args, test.field)
			} else {
				args[test.field] = test.value
			}
			result := callMCPTool(t, client, preparedCorrectionTool, args)
			if !result.IsError || result.StructuredContent != nil {
				t.Fatalf("unexpected accepted arguments: %+v", result)
			}
		})
	}
	args := valid()
	args["revision"] = json.Number("1.00000000000000001")
	expectMCPToolError(t, callMCPTool(t, client, preparedCorrectionTool, args), apiError{Code: "invalid_request", Field: "revision"})
	args = valid()
	args["fraction"] = map[string]any{"numerator": 1, "denominator": json.Number("3e0")}
	expectMCPToolError(t, callMCPTool(t, client, preparedCorrectionTool, args), apiError{Code: "invalid_request", Field: "fraction.denominator"})
}

func TestCorrectPreparedMealPortionThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	rest := NewHandler(store, testSessions{account: owner})
	batch := preparedPortionFixture(t, store, rest, nil)
	portionsPath := preparedBatchesPath + "/" + batch.ID + "/portions"
	quarter := preparedPortionBody("whole", 1, 4)
	first := decode[nutrition.Meal](t, request(rest, http.MethodPost, portionsPath, "first-quarter", quarter), http.StatusCreated)
	second := decode[nutrition.Meal](t, request(rest, http.MethodPost, portionsPath, "second-quarter", quarter), http.StatusCreated)
	ordinary, err := store.Create(ctx, owner, "ordinary-meal", nutrition.CreateMeal{Name: "Тестовая запись", Date: "2026-11-25", Grams: 25})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := store.Create(ctx, "other-account", "foreign-meal", nutrition.CreateMeal{Name: "Чужая запись", Date: "2026-11-24", Grams: 25})
	if err != nil {
		t.Fatal(err)
	}
	before := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, "/v1/sync/snapshot", "", ""), http.StatusOK)

	binding := mcpauth.GrantBinding{
		Issuer: "https://auth.example.test/realms/pilot", Subject: "prepared-owner", ClientID: "prepared-client",
		Resource: "https://mcp.example.test/mcp",
	}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id)
		VALUES ($1,$2,$3)`, binding.Issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	bothScopes := []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, bothScopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{}
	for credential, scopes := range map[string][]string{
		"both": bothScopes, "meals": {mcpauth.ScopeWrite}, "inventory": {mcpauth.ScopeInventoryWrite},
	} {
		verifier[credential] = mcpauth.Principal{Issuer: binding.Issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes}
	}
	handler, err := NewOAuthMCPHandler(store, binding.Resource, binding.Issuer, verifier, grants)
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
	both := connect("both")
	if findPreparedCorrectionTool(t, both) == nil {
		t.Fatal("both write scopes should open the tool without the read scope")
	}
	const operation = "correct-prepared-third"
	args := preparedCorrectionArgs(first.ID, first.Revision, 1, 3, operation)
	assertUnavailable := func(client *mcp.ClientSession, args map[string]any) {
		t.Helper()
		if findPreparedCorrectionTool(t, client) != nil {
			t.Fatal("the tool was advertised without both effective scopes")
		}
		expectMCPToolUnavailable(t, client, preparedCorrectionTool, args)
	}
	for _, credential := range []string{"meals", "inventory"} {
		assertUnavailable(connect(credential), args)
	}
	for _, test := range []struct {
		id                     string
		numerator, denominator int64
		want                   apiError
	}{
		{foreign.ID, 1, 3, apiError{Code: "meal_not_found"}},
		{ordinary.ID, 1, 3, apiError{Code: "meal_has_no_prepared_portion"}},
		{first.ID, 5, 4, apiError{Code: "invalid_request", Field: "fraction"}},
		{first.ID, 4, 5, apiError{Code: "insufficient_prepared_batch"}},
	} {
		rejected := preparedCorrectionArgs(test.id, 1, test.numerator, test.denominator, "reject-prepared")
		expectMCPToolError(t, callMCPTool(t, both, preparedCorrectionTool, rejected), test.want)
	}
	expectPreparedBatchFraction(t, rest, batch.ID, 1, 2)

	result := callMCPTool(t, both, preparedCorrectionTool, args)
	mealPath := "/v1/meals/" + first.ID
	updatedResponse := request(rest, http.MethodGet, mealPath, "", "")
	updated := decode[nutrition.Meal](t, updatedResponse, http.StatusOK)
	want := first
	want.Revision++
	want.ProteinMg = new(5833)
	want.PreparedPortion = &nutrition.PreparedPortion{BatchID: batch.ID, Fraction: nutrition.PreparedBatchFraction{Numerator: 1, Denominator: 3}}
	wantWire := decode[map[string]any](t, updatedResponse, http.StatusOK)
	if _, hasGrams := wantWire["grams"]; hasGrams || !reflect.DeepEqual(updated, want) ||
		result.IsError || !reflect.DeepEqual(result.StructuredContent, wantWire) {
		t.Fatalf("unexpected correction: MCP %+v, REST %+v", result, updated)
	}
	retry := request(rest, http.MethodPatch, mealPath+"/prepared-portion", operation, correctPreparedPortionBody(first.Revision, "whole", 2, 6))
	if replayed := decode[map[string]any](t, retry, http.StatusOK); !reflect.DeepEqual(replayed, wantWire) {
		t.Fatalf("REST retry returned %+v, want %+v", replayed, wantWire)
	}
	if replayed := callMCPTool(t, both, preparedCorrectionTool, args); replayed.IsError || !reflect.DeepEqual(replayed.StructuredContent, wantWire) {
		t.Fatalf("MCP retry returned %+v, want %+v", replayed, wantWire)
	}
	stale := preparedCorrectionArgs(first.ID, first.Revision, 1, 2, "stale-prepared")
	expectMCPToolError(t, callMCPTool(t, both, preparedCorrectionTool, stale), apiError{Code: "revision_conflict", Current: &updated})
	stale["idempotency_key"] = operation
	expectMCPToolError(t, callMCPTool(t, both, preparedCorrectionTool, stale), apiError{Code: "operation_id_reused"})
	if _, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeWrite}); err != nil {
		t.Fatal(err)
	}
	assertUnavailable(both, preparedCorrectionArgs(first.ID, updated.Revision, 1, 2, "after-scope-loss"))

	expectPreparedBatchFraction(t, rest, batch.ID, 5, 12)
	if meal := decode[nutrition.Meal](t, request(rest, http.MethodGet, "/v1/meals/"+second.ID, "", ""), http.StatusOK); !reflect.DeepEqual(meal, second) {
		t.Fatalf("the second portion changed: %+v", meal)
	}
	summary := decode[nutrition.Summary](t, request(rest, http.MethodGet, date, "", ""), http.StatusOK)
	if summary.MealCount != 2 || summary.ProteinCount != 2 || summary.KnownProtein == nil || *summary.KnownProtein != 10208 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	revisions := decode[[]nutrition.Meal](t, request(rest, http.MethodGet, mealPath+"/revisions", "", ""), http.StatusOK)
	if !reflect.DeepEqual(revisions, []nutrition.Meal{first, updated}) {
		t.Fatalf("expected one new revision: %+v", revisions)
	}
	changesPath := "/v1/sync/changes?after=" + strconv.FormatInt(before.Cursor, 10)
	changes := decode[nutrition.SyncPage](t, request(rest, http.MethodGet, changesPath, "", ""), http.StatusOK)
	if changes.HasMore || changes.Cursor != before.Cursor+1 || len(changes.Changes) != 1 {
		t.Fatalf("expected one correction event: %+v", changes)
	}
	if event := changes.Changes[0]; event.Cursor != changes.Cursor || event.Kind != "upsert" ||
		event.MealID != first.ID || !reflect.DeepEqual(event.Meal, &updated) {
		t.Fatalf("unexpected correction event: %+v", event)
	}
}
