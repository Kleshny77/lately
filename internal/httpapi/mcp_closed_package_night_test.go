package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestClosedPackagePortionFollowsCorrectedNightThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/realms/pilot"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "bundle-client", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`,
		issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{"both": {Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes}}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	connect := func() *mcp.ClientSession {
		t.Helper()
		session, err := mealMCPClient(ctx, server.URL+"/mcp", "both")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session
	}
	client := connect()

	rest := NewHandler(store, testSessions{account: owner})
	product, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{Name: "Тестовый десерт", Identity: &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{Brand: "Пример", Name: "Ягодный", PackageQuantityMilli: 180000, PackageUnit: "g"}}})
	if err != nil {
		t.Fatal(err)
	}
	nutrient := func(code, unit string, amount int64) nutrition.ProductNutrientInput {
		return nutrition.ProductNutrientInput{
			NutrientCode: code, Unit: unit, BasisUnit: "g", BasisMilli: 100000, AmountMilli: &amount,
		}
	}
	_, err = store.RecordProductComposition(ctx, owner, product.ID, nutrition.ProductCompositionInput{
		SourceURL: "https://example.test/label",
		Nutrients: []nutrition.ProductNutrientInput{
			nutrient("energy", "kcal", 120000), nutrient("protein", "g", 7000),
			nutrient("fat", "g", 0), nutrient("carbohydrate", "g", 22000),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	row, _, err := store.CreateReceipt(ctx, owner, nutrition.CreateReceipt{FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "2", FD: "42", FP: "8"}, PurchasedAt: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC), Items: []nutrition.ReceiptItem{{Name: product.Name, Identity: product.Identity, QuantityMilli: 1000, QuantityUnit: "piece"}}})
	if err != nil {
		t.Fatal(err)
	}
	lot, _, err := store.ReceiveStockLot(ctx, owner, nutrition.ReceiveStockLot{ReceiptID: row.ID, ItemPosition: 1})
	if err != nil {
		t.Fatal(err)
	}
	expectStockBalance(t, rest, lot.ID, 1000)
	finish := func() nutrition.FinishedStockLot {
		return decodeStockMealTool[nutrition.FinishedStockLot](t, callMCPTool(t, client, finishStockLotTool, map[string]any{"lot_id": lot.ID, "confirmed": true, "idempotency_key": "close-dessert"}))
	}
	const day = "2026-12-05"
	const prev = "2026-12-04"
	const at = day + "T03:00:00.123456+03:00"
	for _, d := range []string{prev, day, "2026-12-06"} {
		night := foodDayNightBody(0, d+"T02:00:00+03:00", d+"T07:00:00+03:00", "Europe/Moscow")
		expectStatus(t, request(rest, http.MethodPut, foodDayNightTestPath+d, "", night), http.StatusOK)
	}
	wait := map[string]any{"items": []any{map[string]any{"needs_grams": map[string]any{"name": product.Name, "date": day, "consumed_at": at, "idempotency_key": "final-third"}}}}
	pending := decodeStockMealTool[recordMealItemsResult](t, callMCPTool(t, client, "record_meal_items", wait)).Items[0]
	if pending.Status != "needs_grams" || pending.ConsumedAt == nil || pending.Date != day {
		t.Fatal(pending)
	}
	before, err := store.Snapshot(ctx, owner)
	if err != nil || len(before.Meals) != 0 {
		t.Fatal(before, err)
	}
	closed := finish()
	expectStockBalance(t, rest, lot.ID, 0)
	client = connect()
	h := decodeStockMealTool[packageResult](t, callMCPTool(t, client, packageTool, map[string]any{"query": product.Name}))
	if len(h.ReceiptLots) != 1 || h.LotsHasMore || h.ReceiptLots[0].LotID != closed.LotID {
		t.Fatal(h)
	}
	part := decodeStockMealTool[packageResult](t, callMCPTool(t, client, packageTool, map[string]any{"lot_id": h.ReceiptLots[0].LotID, "fraction": packageFraction{1, 3}}))
	if part.PortionGrams != 60 || part.Lot.Product.ID != product.ID {
		t.Fatal(part)
	}
	args := map[string]any{"items": []any{map[string]any{"recording": map[string]any{"name": product.Name, "date": pending.Date, "consumed_at": *pending.ConsumedAt, "grams": part.PortionGrams, "product_id": part.Lot.Product.ID, "idempotency_key": pending.IdempotencyKey}}}}
	record := func(session *mcp.ClientSession) (recordMealItemsResult, nutrition.FoodDayNutrition) {
		t.Helper()
		reply := callMCPTool(t, session, "record_meal_items", args)
		if reply.IsError || len(reply.Content) != 2 {
			t.Fatalf("want receipt and current food day: %+v", reply)
		}
		block, ok := reply.Content[1].(*mcp.TextContent)
		if !ok {
			t.Fatalf("food day summary is not text: %+v", reply.Content[1])
		}
		var payload mcpFoodDayAfterWrite
		if err := json.Unmarshal([]byte(block.Text), &payload); err != nil || payload.Unavailable || len(payload.FoodDays) != 1 {
			t.Fatalf("invalid post-write food day: %s (%v)", block.Text, err)
		}
		receipt := decodeStockMealTool[recordMealItemsResult](t, reply)
		if len(receipt.Items) != 1 || receipt.Items[0].Recording == nil {
			t.Fatalf("expected one recorded portion: %+v", receipt)
		}
		return receipt, payload.FoodDays[0]
	}
	checkTotals := func(got nutrition.FoodDayNutrition, date string) {
		t.Helper()
		if got.Date != date || got.MealCount != 1 || got.Period != nutrition.WakeFoodDayConfirmedWake ||
			!reflect.DeepEqual(got.EnergyKcal.Known, new("72")) ||
			!reflect.DeepEqual(got.ProteinMg.Known, new("4200")) ||
			!reflect.DeepEqual(got.FatG.Known, new("0")) ||
			!reflect.DeepEqual(got.CarbohydrateG.Known, new("13.2")) {
			t.Fatalf("unexpected food day nutrition for %s: %+v", date, got)
		}
	}
	receipt, originalDay := record(client)
	meal := receipt.Items[0].Recording.Meal
	instant, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		t.Fatal(err)
	}
	if meal.ID == "" || meal.Date != day || meal.ConsumedAt == nil || !meal.ConsumedAt.Equal(instant) || meal.Grams != 60 || meal.Revision != 1 {
		t.Fatalf("portion lost original time, mass or revision: %+v", meal)
	}
	checkTotals(originalDay, prev)

	checkDay := func(session *mcp.ClientSession, date string, containsMeal bool) {
		t.Helper()
		chat := decodeStockMealTool[mcpWakeFoodDayOverview](t, callMCPTool(t, session, wakeFoodDayToolName, map[string]any{"date": date}))
		restDay := decode[nutrition.WakeFoodDayOverview](t, request(rest, http.MethodGet,
			"/v1/nutrition/food-days/"+date+"/overview", "", ""), http.StatusOK)
		if !reflect.DeepEqual(chat.WakeFoodDayOverview, restDay) {
			t.Fatalf("REST and MCP disagree for %s: %+v / %+v", date, restDay, chat)
		}
		if !containsMeal {
			if len(chat.Meals) != 0 || chat.Summary.MealCount != 0 || chat.Nutrition.MealCount != 0 ||
				chat.Nutrition.EnergyKcal.Known != nil || chat.Nutrition.ProteinMg.Known != nil ||
				chat.Nutrition.FatG.Known != nil || chat.Nutrition.CarbohydrateG.Known != nil {
				t.Fatalf("expected empty food day %s: %+v", date, chat)
			}
			return
		}
		checkTotals(chat.Nutrition, date)
		if len(chat.Meals) != 1 || chat.Summary.MealCount != 1 ||
			chat.Meals[0].ID != meal.ID || chat.Meals[0].RecordedDate != day ||
			chat.Meals[0].ConsumedAt == nil || !chat.Meals[0].ConsumedAt.Equal(instant) ||
			chat.Meals[0].Basis != nutrition.WakeFoodDayConfirmedWake {
			t.Fatalf("expected same timed portion on %s: %+v", date, chat)
		}
	}
	checkDay(client, prev, true)
	checkDay(client, day, false)
	checkSnapshot := func() {
		t.Helper()
		snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
		if len(snapshot.Meals) != 1 || snapshot.Cursor != before.Cursor+1 || !reflect.DeepEqual(snapshot.Meals[0], meal) {
			t.Fatalf("unexpected diary facts or duplicate revision: %+v", snapshot)
		}
		expectStockBalance(t, rest, lot.ID, 0)
	}
	checkSnapshot()

	// At 03:00 the portion was closer to 02:00 than 07:00.
	// Correcting this same night to 00:00–04:00 puts it closer to waking.
	correctedNight := foodDayNightBody(1, day+"T00:00:00+03:00", day+"T04:00:00+03:00", "Europe/Moscow")
	expectStatus(t, request(rest, http.MethodPut, foodDayNightTestPath+day, "", correctedNight), http.StatusOK)
	client = connect()
	checkDay(client, prev, false)
	checkDay(client, day, true)

	replay, currentDay := record(client)
	if !reflect.DeepEqual(replay, receipt) {
		t.Fatalf("replay changed original receipt: %+v", replay)
	}
	checkTotals(currentDay, day)
	checkDay(client, day, true)
	checkDay(client, prev, false)
	if !reflect.DeepEqual(closed, finish()) {
		t.Fatal("package close replay changed its receipt")
	}
	checkSnapshot()
}
