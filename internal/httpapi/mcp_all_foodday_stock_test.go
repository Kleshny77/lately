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

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestStockAndUnknownPieceWritesReturnCurrentFoodDay(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const (
		day      = "2026-12-04"
		nextDay  = "2026-12-05"
		issuer   = "https://auth.example.test/stock-foodday"
		resource = "https://mcp.example.test/mcp"
	)
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "stock-foodday", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)`, issuer, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{
		"full":  {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes},
		"write": {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}},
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
	client, writeOnly := connect("full"), connect("write")
	rest := NewHandler(store, testSessions{account: owner})
	saveNight := func(label string) {
		t.Helper()
		body := foodDayNightBody(0, label+"T02:00:00+03:00", label+"T07:00:00+03:00", "Europe/Moscow")
		expectStatus(t, request(rest, http.MethodPut, foodDayNightTestPath+label, "", body), http.StatusOK)
	}
	saveNight(day)

	product, err := store.CreateProduct(ctx, owner, "Условные хлопья")
	if err != nil {
		t.Fatal(err)
	}
	nutrient := func(code, unit string, amount int64) nutrition.ProductNutrientInput {
		return nutrition.ProductNutrientInput{
			NutrientCode: code, Unit: unit, BasisUnit: "g", BasisMilli: 100000, AmountMilli: &amount,
		}
	}
	version, err := store.RecordProductComposition(ctx, owner, product.ID, nutrition.ProductCompositionInput{
		SourceURL: "https://example.test/label", Nutrients: []nutrition.ProductNutrientInput{
			nutrient("energy", "kcal", 120000), nutrient("protein", "g", 7000),
			nutrient("fat", "g", 0), nutrient("carbohydrate", "g", 22000),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	stock, created, err := store.ReceiveManualStockLot(ctx, owner, "buy-ingredient", nutrition.CreateManualStockLot{
		ProductID: product.ID, PurchasedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		QuantityMilli: 100000, QuantityUnit: "g",
	})
	if err != nil || !created {
		t.Fatalf("seed stock: created=%t, err=%v", created, err)
	}

	summary := func(reply *mcp.CallToolResult) nutrition.FoodDayNutrition {
		t.Helper()
		if reply.IsError || len(reply.Content) != 2 {
			t.Fatalf("write must return receipt and day summary: %+v", reply)
		}
		block, ok := reply.Content[1].(*mcp.TextContent)
		if !ok {
			t.Fatalf("summary is not text content: %+v", reply.Content[1])
		}
		var payload mcpFoodDayAfterWrite
		if err := json.Unmarshal([]byte(block.Text), &payload); err != nil || payload.Unavailable || len(payload.FoodDays) != 1 {
			t.Fatalf("invalid post-write summary: %s (%v)", block.Text, err)
		}
		return payload.FoodDays[0]
	}
	check := func(got nutrition.FoodDayNutrition, label string, period nutrition.WakeFoodDayBasis,
		energy, protein, carbs string, count int, missingIDs ...string,
	) {
		t.Helper()
		if got.Date != label || got.Period != period || got.MealCount != count ||
			!reflect.DeepEqual(got.EnergyKcal.Known, new(energy)) || !reflect.DeepEqual(got.ProteinMg.Known, new(protein)) ||
			!reflect.DeepEqual(got.FatG.Known, new("0")) || !reflect.DeepEqual(got.CarbohydrateG.Known, new(carbs)) {
			t.Fatalf("unexpected day totals: %+v", got)
		}
		for _, metric := range []nutrition.FoodDayNutrientCoverage{got.EnergyKcal, got.FatG, got.CarbohydrateG} {
			if len(metric.Missing) != len(missingIDs) {
				t.Fatalf("unexpected coverage: %+v", metric)
			}
			for _, id := range missingIDs {
				if !slices.ContainsFunc(metric.Missing, func(m nutrition.FoodDayMissingMeal) bool { return m.ID == id }) {
					t.Fatalf("missing contribution %s absent: %+v", id, got)
				}
			}
		}
	}
	read := func(session *mcp.ClientSession, label string) nutrition.FoodDayNutrition {
		t.Helper()
		return decodeStockMealTool[mcpWakeFoodDayOverview](t, callMCPTool(t, session, wakeFoodDayToolName, map[string]any{"date": label})).Nutrition
	}
	normal := callMCPTool(t, client, "record_meal_items", map[string]any{"items": []map[string]any{{"recording": map[string]any{
		"idempotency_key": "morning-stock-pilot", "name": product.Name, "date": day, "grams": 100,
		"composition_version_id": version.ID, "consumed_at": day + "T12:00:00+03:00",
	}}}})
	check(summary(normal), day, nutrition.WakeFoodDayConfirmedWake, "120", "7000", "22", 1)

	mixedArgs := map[string]any{
		"idempotency_key": "late-mixed-stock", "name": "Вымышленная смесь", "date": nextDay, "grams": 100,
		"consumed_at": nextDay + "T06:00:00+03:00", "protein_mg_per_100g": 5000,
		"components": []map[string]any{
			{"name": product.Name, "stock_debit": map[string]any{"lot_id": stock.ID, "quantity_unit": "g",
				"quantity_milli": "10000", "expected_remaining_milli": "100000"}},
			{"name": "Неизвестный вес"},
		},
	}
	mixedCall := callMCPTool(t, client, recordComponentStockMealTool, mixedArgs)
	mixed := decodeStockMealTool[mcpComponentStockMealResult](t, mixedCall)
	if len(mixed.Components) != 2 || mixed.Components[0].Status != "completed" || mixed.Components[1].Status != "pending" {
		t.Fatalf("unexpected stock outcomes: %+v", mixed)
	}
	check(summary(mixedCall), day, nutrition.WakeFoodDayConfirmedWake, "120", "12000", "22", 2, mixed.Meal.ID)

	pieceArgs := map[string]any{"idempotency_key": "two-unknown-pieces", "name": product.Name, "product_id": product.ID,
		"date": day, "pieces": "2", "source_text": "две штуки"}
	pieceCall := callMCPTool(t, client, recordPieceMealTool, pieceArgs)
	piece := decodeStockMealTool[nutrition.Meal](t, pieceCall)
	if piece.HouseholdPortion == nil || piece.HouseholdPortion.MassStatus != "unknown" {
		t.Fatalf("piece mass was guessed: %+v", piece)
	}
	check(summary(pieceCall), day, nutrition.FoodDayNutritionMixed, "120", "12000", "22", 3, mixed.Meal.ID, piece.ID)
	correction := callMCPTool(t, client, "correct_meal_portion", correctionArguments(piece.ID, 50, piece.Revision, "weigh-two-pieces"))
	check(summary(correction), day, nutrition.FoodDayNutritionMixed, "180", "15500", "33", 3, mixed.Meal.ID)
	check(read(client, day), day, nutrition.FoodDayNutritionMixed, "180", "15500", "33", 3, mixed.Meal.ID)

	saveNight(nextDay)
	check(read(client, day), day, nutrition.FoodDayNutritionMixed, "180", "10500", "33", 2)
	confirmed := callMCPTool(t, client, checkComponentStockMealTool, mixedArgs)
	receipt := decodeStockMealTool[checkedComponentStockMeal](t, confirmed)
	if receipt.Status != "confirmed" || !reflect.DeepEqual(receipt.Recording, &mixed) {
		t.Fatalf("late night changed original receipt: %+v", receipt)
	}
	newDay := summary(confirmed)
	if newDay.Date != nextDay || newDay.Period != nutrition.WakeFoodDayConfirmedWake || newDay.MealCount != 1 ||
		newDay.EnergyKcal.Known != nil || newDay.FatG.Known != nil || newDay.CarbohydrateG.Known != nil ||
		len(newDay.FatG.Missing) != 1 || newDay.FatG.Missing[0].ID != mixed.Meal.ID || len(newDay.CarbohydrateG.Missing) != 1 || newDay.CarbohydrateG.Missing[0].ID != mixed.Meal.ID || !reflect.DeepEqual(newDay.ProteinMg.Known, new("5000")) ||
		len(newDay.EnergyKcal.Missing) != 1 || newDay.EnergyKcal.Missing[0].ID != mixed.Meal.ID {
		t.Fatalf("fresh receipt check did not follow corrected food day: %+v", newDay)
	}
	for _, spec := range []struct {
		tool string
		args map[string]any
	}{
		{recordComponentStockMealTool, mixedArgs}, {checkComponentStockMealTool, mixedArgs}, {recordPieceMealTool, pieceArgs},
	} {
		reply := callMCPTool(t, writeOnly, spec.tool, spec.args)
		if reply.IsError || len(reply.Content) != 1 {
			t.Fatalf("write-only %s disclosed day summary or lost write receipt: %+v", spec.tool, reply)
		}
	}
	expectStockBalance(t, rest, stock.ID, 90000)
	snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(snapshot.Meals) != 3 || snapshot.Cursor != 4 {
		t.Fatalf("retries or night update changed diary facts: %+v", snapshot)
	}

	edit := correctionArguments(mixed.Meal.ID, 150, mixed.Meal.Revision, "weigh-mixed")
	for _, session := range []*mcp.ClientSession{client, connect("full")} {
		updated := callMCPTool(t, session, "correct_meal_portion", edit)
		current := decodeStockMealTool[nutrition.Meal](t, updated)
		if current.ID != mixed.Meal.ID || current.Grams != 150 || current.Revision != 2 {
			t.Fatalf("unexpected correction: %+v", current)
		}
		replay := callMCPTool(t, session, recordComponentStockMealTool, mixedArgs)
		if !reflect.DeepEqual(decodeStockMealTool[mcpComponentStockMealResult](t, replay), mixed) {
			t.Fatal("original component receipt changed after correction")
		}
		for _, totals := range []nutrition.FoodDayNutrition{summary(updated), summary(replay), read(session, nextDay)} {
			if totals.Date != nextDay || totals.MealCount != 1 || !reflect.DeepEqual(totals.ProteinMg.Known, new("7500")) {
				t.Fatalf("stale totals after correction: %+v", totals)
			}
		}
		expectStockBalance(t, rest, stock.ID, 90000)
	}
	after := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(after.Meals) != 3 || after.Cursor != snapshot.Cursor+1 {
		t.Fatalf("unexpected changes after replay: %+v", after)
	}

	for range 2 {
		path := "/v1/meals/" + mixed.Meal.ID + "?revision=2"
		expectStatus(t, request(rest, http.MethodDelete, path, "remove-corrected-mix", ""), http.StatusNoContent)
		expectStockBalance(t, rest, stock.ID, 100000)
		if got := read(client, nextDay); got.MealCount != 0 || got.ProteinMg.Known != nil {
			t.Fatalf("deleted meal still counted: %+v", got)
		}
		check(read(client, day), day, nutrition.FoodDayNutritionMixed, "180", "10500", "33", 2)
	}

	// A delayed retry is evidence of the original write, not a new active meal.
	late := connect("full")
	deleted := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(deleted.Meals) != 2 || deleted.Cursor != after.Cursor+1 {
		t.Fatalf("unexpected deletion: %+v", deleted)
	}
	for _, tool := range []string{recordComponentStockMealTool, checkComponentStockMealTool} {
		reply := callMCPTool(t, late, tool, mixedArgs)
		if tool == recordComponentStockMealTool {
			if !reflect.DeepEqual(decodeStockMealTool[mcpComponentStockMealResult](t, reply), mixed) {
				t.Fatal("changed original receipt")
			}
		} else if !reflect.DeepEqual(decodeStockMealTool[checkedComponentStockMeal](t, reply), receipt) {
			t.Fatal("changed recording confirmation")
		}
		if len(reply.Content) != 2 {
			t.Fatalf("%s: missing nutrition status", tool)
		}
		block, ok := reply.Content[1].(*mcp.TextContent)
		var payload mcpFoodDayAfterWrite
		if !ok || json.Unmarshal([]byte(block.Text), &payload) != nil || !payload.Unavailable || len(payload.FoodDays) != 0 {
			t.Fatalf("%s: unexpected totals for deleted meal: %+v", tool, payload)
		}
		expectStockBalance(t, rest, stock.ID, 100000)
		if got := read(late, nextDay); got.MealCount != 0 || got.ProteinMg.Known != nil {
			t.Fatalf("meal restored: %+v", got)
		}
		check(read(late, day), day, nutrition.FoodDayNutritionMixed, "180", "10500", "33", 2)
		current := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
		if current.Cursor != deleted.Cursor || !reflect.DeepEqual(current.Meals, deleted.Meals) {
			t.Fatalf("%s changed diary after deletion", tool)
		}
	}
}
