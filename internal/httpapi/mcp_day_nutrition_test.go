package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestMealWriteReturnsCurrentDayNutritionThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const (
		day      = "2026-12-04"
		issuer   = "https://auth.example.test/realms/nutrition"
		resource = "https://mcp.example.test/mcp"
	)
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "day-nutrition", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)`, issuer, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{
		"full":       {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes},
		"write-only": {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: []string{mcpauth.ScopeWrite}},
	}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	connect := func(token string) *mcp.ClientSession {
		t.Helper()
		client, err := mealMCPClient(ctx, server.URL+"/mcp", token)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	client := connect("full")
	rest := NewHandler(store, testSessions{account: owner})

	product, err := store.CreateProduct(ctx, owner, "Условная овсянка")
	if err != nil {
		t.Fatal(err)
	}
	nutrient := func(code, unit string, amount int64) nutrition.ProductNutrientInput {
		return nutrition.ProductNutrientInput{
			NutrientCode: code, Unit: unit, BasisUnit: "g", BasisMilli: 100000, AmountMilli: &amount,
		}
	}
	composition, err := store.RecordProductComposition(ctx, owner, product.ID, nutrition.ProductCompositionInput{
		SourceURL: "https://example.test/label",
		Nutrients: []nutrition.ProductNutrientInput{
			nutrient("energy", "kcal", 120000), nutrient("protein", "g", 7000),
			nutrient("fat", "g", 0), nutrient("carbohydrate", "g", 22000),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	snack := decode[nutrition.Meal](t, request(rest, http.MethodPost, householdMealsPath, "earlier-snack", fmt.Sprintf(`{
		"name":"Перекус без веса","date":%q,"composition_version_id":%q,
		"household_portion":{"unit":"piece","quantity_min_milli":1000,"quantity_max_milli":1000,"source_text":"одна штука"}
	}`, day, composition.ID)), http.StatusCreated)

	batch := map[string]any{"items": []map[string]any{{"recording": map[string]any{
		"idempotency_key": "morning-meal", "name": "Условная овсянка", "date": day, "grams": 100,
		"composition_version_id": composition.ID, "consumed_at": day + "T08:00:00+03:00",
	}}}}
	readDay := func() nutrition.FoodDayNutrition {
		t.Helper()
		return decodeStockMealTool[mcpWakeFoodDayOverview](t, callMCPTool(t, client, wakeFoodDayToolName, map[string]any{"date": day})).Nutrition
	}
	dayAfterWrite := func(reply *mcp.CallToolResult) nutrition.FoodDayNutrition {
		t.Helper()
		if reply.IsError || len(reply.Content) != 2 {
			t.Fatalf("want receipt and nutrition blocks: %+v", reply)
		}
		text, ok := reply.Content[1].(*mcp.TextContent)
		if !ok {
			t.Fatalf("nutrition result is not a text block: %+v", reply.Content[1])
		}
		var payload mcpFoodDayAfterWrite
		if err := json.Unmarshal([]byte(text.Text), &payload); err != nil || len(payload.FoodDays) != 1 || payload.Unavailable {
			t.Fatalf("invalid post-write nutrition: %s (%v)", text.Text, err)
		}
		return payload.FoodDays[0]
	}
	checkTotals := func(got nutrition.FoodDayNutrition, period nutrition.WakeFoodDayBasis, energy, protein, fat, carbs string, missing []nutrition.FoodDayMissingMeal) {
		t.Helper()
		if got.Date != day || got.Period != period || got.MealCount != 2 {
			t.Fatalf("unexpected period or meal count: %+v", got)
		}
		for _, metric := range []struct {
			got  nutrition.FoodDayNutrientCoverage
			want string
		}{
			{got.EnergyKcal, energy}, {got.ProteinMg.FoodDayNutrientCoverage, protein}, {got.FatG, fat}, {got.CarbohydrateG, carbs},
		} {
			if metric.got.Known == nil || *metric.got.Known != metric.want || !reflect.DeepEqual(metric.got.Missing, missing) {
				t.Fatalf("coverage %+v, want %s and missing %+v", metric.got, metric.want, missing)
			}
		}
	}

	written := callMCPTool(t, client, "record_meal_items", batch)
	receipt := decodeStockMealTool[recordMealItemsResult](t, written)
	if len(receipt.Items) != 1 || receipt.Items[0].Recording == nil {
		t.Fatalf("unexpected recording: %+v", receipt)
	}
	missing := []nutrition.FoodDayMissingMeal{{ID: snack.ID, Name: snack.Name}}
	checkTotals(dayAfterWrite(written), nutrition.WakeFoodDayRecordedDate, "120", "7000", "0", "22", missing)
	checkTotals(readDay(), nutrition.WakeFoodDayRecordedDate, "120", "7000", "0", "22", missing)

	night := foodDayNightBody(0, day+"T02:00:00+03:00", day+"T07:00:00+03:00", "Europe/Moscow")
	expectStatus(t, request(rest, http.MethodPut, foodDayNightTestPath+day, "", night), http.StatusOK)
	checkTotals(readDay(), nutrition.WakeFoodDayRecordedDate, "120", "7000", "0", "22", missing)
	const tomorrow = "2026-12-05"
	nextNight := foodDayNightBody(0, tomorrow+"T02:00:00+03:00", tomorrow+"T07:00:00+03:00", "Europe/Moscow")
	expectStatus(t, request(rest, http.MethodPut, foodDayNightTestPath+tomorrow, "", nextNight), http.StatusOK)
	mixed := readDay()
	checkTotals(mixed, nutrition.FoodDayNutritionMixed, "120", "7000", "0", "22", missing)
	if !reflect.DeepEqual(mixed.PeriodBases, []nutrition.WakeFoodDayBasis{nutrition.WakeFoodDayConfirmedWake, nutrition.WakeFoodDayRecordedDate}) {
		t.Fatalf("mixed day omitted a period basis: %+v", mixed.PeriodBases)
	}
	correction := correctionArguments(snack.ID, 50, snack.Revision, "weigh-earlier-snack")
	corrected := callMCPTool(t, client, "correct_meal_portion", correction)
	live := decodeStockMealTool[nutrition.Meal](t, corrected)
	if live.ID != snack.ID || live.Grams != 50 {
		t.Fatalf("correction returned wrong entry: %+v", live)
	}
	noMissing := []nutrition.FoodDayMissingMeal{}
	checkTotals(dayAfterWrite(corrected), nutrition.FoodDayNutritionMixed, "180", "10500", "0", "33", noMissing)
	checkTotals(readDay(), nutrition.FoodDayNutritionMixed, "180", "10500", "0", "33", noMissing)

	replayed := callMCPTool(t, client, "record_meal_items", batch)
	if !reflect.DeepEqual(decodeStockMealTool[recordMealItemsResult](t, replayed), receipt) {
		t.Fatal("fresh summary changed the original operation receipt")
	}
	checkTotals(dayAfterWrite(replayed), nutrition.FoodDayNutritionMixed, "180", "10500", "0", "33", noMissing)
	withoutRead := callMCPTool(t, connect("write-only"), "correct_meal_portion", correction)
	if withoutRead.IsError || len(withoutRead.Content) != 1 {
		t.Fatalf("write-only grant received a diary summary or lost its receipt: %+v", withoutRead)
	}
	snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(snapshot.Meals) != 2 || snapshot.Cursor != 3 {
		t.Fatalf("post-write read or retry duplicated a mutation: %+v", snapshot)
	}
	original := receipt.Items[0].Recording.Meal
	deletePath := fmt.Sprintf("/v1/meals/%s?revision=%d", original.ID, original.Revision)
	expectStatus(t, request(rest, http.MethodDelete, deletePath, "delete-recorded-meal", ""), http.StatusNoContent)
	afterDeletion := callMCPTool(t, client, "record_meal_items", batch)
	if !reflect.DeepEqual(decodeStockMealTool[recordMealItemsResult](t, afterDeletion), receipt) {
		t.Fatal("reading a removed meal changed the original operation receipt")
	}
	if len(afterDeletion.Content) != 2 {
		t.Fatalf("read failure was not reported separately: %+v", afterDeletion)
	}
	detail, ok := afterDeletion.Content[1].(*mcp.TextContent)
	var unavailable mcpFoodDayAfterWrite
	if !ok || json.Unmarshal([]byte(detail.Text), &unavailable) != nil || !unavailable.Unavailable || len(unavailable.FoodDays) != 0 {
		t.Fatalf("expected unavailable summary after deletion: %+v", afterDeletion.Content[1])
	}
	after := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(after.Meals) != 1 || after.Meals[0].ID != snack.ID || after.Cursor != 4 {
		t.Fatalf("retry recreated a deleted meal: %+v", after)
	}
}
