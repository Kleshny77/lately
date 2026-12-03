package httpapi

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestExplainDailyProteinChangeThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const (
		resource = "https://mcp.example.test/mcp"
		issuer   = "https://auth.example.test/realms/pilot"
		web      = "https://app.example.test"
		foreign  = "other-account"
		date     = "2026-12-03"
	)
	grants := mcpauth.NewGrantStore(pool)
	verifier := oauthReadTestVerifier{}
	addGrant := func(account string, scopes []string) mcpauth.GrantBinding {
		t.Helper()
		binding := mcpauth.GrantBinding{Issuer: issuer, Subject: account, ClientID: account + "-protein-change", Resource: resource}
		if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)`, issuer, account); err != nil {
			t.Fatal(err)
		}
		if _, err := grants.Set(ctx, account, binding, scopes); err != nil {
			t.Fatal(err)
		}
		verifier[account] = mcpauth.Principal{Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes}
		return binding
	}
	binding := addGrant(owner, []string{mcpauth.ScopeRead, mcpauth.ScopeWrite})
	addGrant(foreign, []string{mcpauth.ScopeRead})
	writeOnly := verifier[owner]
	writeOnly.Scopes = []string{mcpauth.ScopeWrite}
	verifier["write-only"] = writeOnly
	handler, err := NewOAuthMCPHandlerWithWebOrigin(store, nil, resource, issuer, verifier, grants, web+"/")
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
	client := connect(owner)
	read := func(client *mcp.ClientSession, date string) dailyProteinChangeResult {
		t.Helper()
		return decodeStockMealTool[dailyProteinChangeResult](t, callMCPTool(t, client, dailyProteinChangeTool, map[string]any{"date": date}))
	}
	create := func(operation string, input nutrition.CreateMeal) nutrition.Meal {
		t.Helper()
		meal, err := store.Create(ctx, owner, operation, input)
		if err != nil {
			t.Fatal(err)
		}
		return meal
	}
	product := func(name string) string {
		t.Helper()
		p, err := store.CreateProduct(ctx, owner, name)
		if err != nil {
			t.Fatal(err)
		}
		return p.ID
	}
	confirm := func(id string, amount int64) {
		t.Helper()
		_, err := store.ConfirmProductComposition(ctx, owner, id, "confirmed-"+id, nutrition.ProductCompositionInput{
			SourceURL: "https://fixture.example.test/packaging",
			Nutrients: []nutrition.ProductNutrientInput{{
				NutrientCode: "protein", Unit: "g", BasisMilli: 100000, BasisUnit: "g", AmountMilli: &amount,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	quantity := func(status string, lower, upper int64) nutrition.ProteinContribution {
		return nutrition.ProteinContribution{Status: status, RangeMg: &nutrition.AmountRange{Min: lower, Max: upper}}
	}

	expectMCPToolUnavailable(t, connect("write-only"), dailyProteinChangeTool, map[string]any{"date": date})
	expectMCPToolError(t, callMCPTool(t, client, dailyProteinChangeTool, map[string]any{"date": "2026-02-29"}), apiError{Code: "invalid_request", Field: "date"})

	yogurt := product("Йогурт")
	meal := create("yogurt", nutrition.CreateMeal{Name: "Йогурт", Date: date, Grams: 150, ProductID: &yogurt,
		ProteinEstimate: &nutrition.ProteinEstimate{ProteinMgPer100g: new(12000), SourceURL: "https://fixture.example.test/estimate"},
	})
	create("bread", nutrition.CreateMeal{Name: "Хлеб", Date: date, Grams: 100, ProteinMgPer100g: new(10000)})
	if initial := read(client, date); initial.LatestChange != nil ||
		!reflect.DeepEqual(initial.CurrentSummary.TotalProteinMg, &nutrition.AmountRange{Min: 28000, Max: 28000}) {
		t.Fatalf("unexpected report before confirmation: %+v", initial)
	}
	confirm(yogurt, 10000)
	snapshotBefore, err := store.Snapshot(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	got := read(client, date)
	change := got.LatestChange
	summary, err := store.Summary(ctx, owner, date)
	if err != nil || !reflect.DeepEqual(got.CurrentSummary, summary) ||
		!reflect.DeepEqual(summary.TotalProteinMg, &nutrition.AmountRange{Min: 25000, Max: 25000}) ||
		change == nil || change.MealID != meal.ID || change.MealName != meal.Name || change.ChangedAt.Before(meal.RecordedAt) ||
		change.MealWebPath != "/#meal="+meal.ID || change.MealURL != web+change.MealWebPath ||
		!reflect.DeepEqual(change.Reasons, []string{"composition_changed"}) ||
		!reflect.DeepEqual(change.Before, quantity("estimated", 18000, 18000)) ||
		!reflect.DeepEqual(change.After, quantity("known", 15000, 15000)) ||
		!reflect.DeepEqual(change.DisplayedDelta, &nutrition.DisplayedProteinDelta{LowerMg: -3000, UpperMg: -3000}) {
		t.Fatalf("unexpected report: %+v, change=%+v, summary=%+v, err=%v", got, change, summary, err)
	}
	if after, err := store.Snapshot(ctx, owner); err != nil || !reflect.DeepEqual(snapshotBefore, after) {
		t.Fatalf("MCP read changed meals or cursor: %+v (%v)", after, err)
	}
	if fromOtherAccount := read(connect(foreign), date); fromOtherAccount.LatestChange != nil || fromOtherAccount.CurrentSummary.MealCount != 0 {
		t.Fatalf("foreign account received data: %+v", fromOtherAccount)
	}

	skipDate := "2026-12-02"
	grains := create("grains", nutrition.CreateMeal{Name: "Крупа", Date: skipDate, Grams: 100, ProteinMgPer100g: new(10000)})
	if _, err := store.Correct(ctx, owner, "correct-portion-only", grains.ID, nutrition.CorrectPortion{Revision: grains.Revision, Grams: 130}); err != nil {
		t.Fatal(err)
	}
	if onlyMass := read(client, skipDate); onlyMass.LatestChange != nil ||
		!reflect.DeepEqual(onlyMass.CurrentSummary.TotalProteinMg, &nutrition.AmountRange{Min: 13000, Max: 13000}) {
		t.Fatalf("portion-only correction counted as a composition change: %+v", onlyMass)
	}

	curd := product("Новая фасовка")
	confirm(curd, 8000)
	if _, err := store.RefineStockMeal(ctx, owner, "refine-package", meal.ID, nutrition.RefineStockMeal{Revision: 2, ProductID: curd, Grams: new(100)}); err != nil {
		t.Fatal(err)
	}
	refined := read(client, date).LatestChange
	if refined == nil || refined.MealID != meal.ID ||
		!reflect.DeepEqual(refined.Reasons, []string{"product_changed", "composition_changed", "portion_changed"}) ||
		!reflect.DeepEqual(refined.Before, quantity("known", 15000, 15000)) ||
		!reflect.DeepEqual(refined.After, quantity("known", 8000, 8000)) {
		t.Fatalf("combined package and portion correction reported incorrectly: %+v", refined)
	}
	if err := store.Delete(ctx, owner, "hide-yogurt", meal.ID, 3); err != nil {
		t.Fatal(err)
	}
	if hidden := read(client, date); hidden.LatestChange != nil || hidden.CurrentSummary.MealCount != 1 {
		t.Fatalf("deleted meal exposed through explanation: %+v", hidden)
	}

	const householdDate = "2026-12-01"
	portionProduct := product("Мягкий сыр")
	if _, err := store.CreateHouseholdMeal(ctx, owner, "household", nutrition.CreateHouseholdMeal{
		Name: "Мягкий сыр", Date: householdDate, ProductID: &portionProduct,
		ProteinEstimate: &nutrition.ProteinEstimate{ProteinMgPer100g: new(10000), SourceURL: "https://fixture.example.test/estimate"},
		HouseholdPortion: &nutrition.HouseholdPortionInput{
			Unit: "piece", QuantityMinMilli: 1000, QuantityMaxMilli: 1000, SourceText: "один кусок",
			Evidence: &nutrition.HouseholdEvidence{Kind: "personal_measure", Description: "Масса куска",
				MassPerUnitMilliGrams: nutrition.AmountRange{Min: 100000, Max: 200000}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	confirm(portionProduct, 12000)
	portion := read(client, householdDate).LatestChange
	if portion == nil || !reflect.DeepEqual(portion.Reasons, []string{"composition_changed"}) ||
		!reflect.DeepEqual(portion.Before, quantity("estimated", 10000, 20000)) ||
		!reflect.DeepEqual(portion.After, quantity("estimated", 12000, 24000)) ||
		!reflect.DeepEqual(portion.DisplayedDelta, &nutrition.DisplayedProteinDelta{LowerMg: 2000, UpperMg: 4000}) {
		t.Fatalf("household range or endpoint deltas changed: %+v", portion)
	}

	const zeroDate = "2026-11-30"
	gel := product("Тестовый десерт")
	create("unknown", nutrition.CreateMeal{Name: "Тестовый десерт", Date: zeroDate, Grams: 100, ProductID: &gel})
	confirm(gel, 0)
	zero := read(client, zeroDate).LatestChange
	if zero == nil || zero.Before.Status != "unknown" || zero.Before.RangeMg != nil ||
		!reflect.DeepEqual(zero.After, quantity("known", 0, 0)) || zero.DisplayedDelta != nil {
		t.Fatalf("unknown contribution treated as zero: %+v", zero)
	}

	if err := grants.Revoke(ctx, owner, binding); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, resource, nil)
	request.Header.Set("Authorization", "Bearer "+owner)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("revoked grant returned %d and %s", recorder.Code, recorder.Body)
	}
}
