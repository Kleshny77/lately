package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestCompactInventoryTracksMixedBundleMealAndFinishedLot(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/stock"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "combined-stock", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)`, issuer, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{"stock": {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes}}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(ctx, server.URL+"/mcp", "stock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	rest := NewHandler(store, testSessions{account: owner})

	card := func(name string, amount int64) nutrition.Product {
		t.Helper()
		p, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{Name: name, Identity: &nutrition.ProductIdentity{
			Variant: &nutrition.ProductVariant{Brand: "Вымышленная марка", Name: name, PackageQuantityMilli: amount, PackageUnit: "g"},
		}})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	spread, crackers := card("Тестовая намазка", 100000), card("Тестовые крекеры", 20000)
	parentProduct := card("Тестовый набор", 120000)
	parent, created, err := store.ReceiveManualStockLot(ctx, owner, "buy-combined-bundle", nutrition.CreateManualStockLot{
		ProductID: parentProduct.ID, PurchasedAt: time.Now().Add(-time.Hour), QuantityMilli: 1000, QuantityUnit: "piece",
	})
	if err != nil || !created {
		t.Fatalf("seed bundle: created=%t, err=%v", created, err)
	}

	read := func(query, mode string) nutrition.CurrentInventorySnapshot {
		t.Helper()
		return decodeStockMealTool[nutrition.CurrentInventorySnapshot](t, callMCPTool(t, client, currentInventoryToolName, map[string]any{
			"query": query, "mode": mode,
		}))
	}
	before := read("", "")
	openArgs := map[string]any{"lot_id": parent.ID, "idempotency_key": "open-combined-bundle", "confirmed": true,
		"components": []map[string]any{
			{"product_id": spread.ID, "quantity_unit": "g", "quantity_milli": "100000"},
			{"product_id": crackers.ID, "quantity_unit": "g", "quantity_milli": "20000"},
		}}
	openBundle := func() mcpOpenedStockBundle {
		t.Helper()
		return decodeStockMealTool[mcpOpenedStockBundle](t, callMCPTool(t, client, openStockBundleTool, openArgs))
	}
	opened := openBundle()
	if len(opened.Components) != 2 || opened.ParentLotID != parent.ID {
		t.Fatalf("invalid opening: %+v", opened)
	}
	spreadID, crackerID := opened.Components[0].LotID, opened.Components[1].LotID
	checkLot := func(query, id, amount, revision string) {
		t.Helper()
		got := read(query, "")
		if len(got.Items) != 1 || got.Items[0].LotID != id || got.Items[0].QuantityMilli != amount ||
			got.Items[0].Source != "bundle_component" || got.Items[0].BundleParentLotID == nil || *got.Items[0].BundleParentLotID != parent.ID || got.Revision != revision {
			t.Fatalf("unexpected component search %q: %+v", query, got)
		}
	}
	afterOpen := read("", "")
	if len(afterOpen.Items) != 2 || afterOpen.Revision == before.Revision {
		t.Fatalf("opening must replace the bundle with components: %+v", afterOpen)
	}
	checkLot("намазка", spreadID, "100000", afterOpen.Revision)
	checkLot("крекеры", crackerID, "20000", afterOpen.Revision)
	legacy := decodeStockMealTool[nutrition.CurrentStockResolution](t, callMCPTool(t, client, "resolve_current_stock", map[string]any{"query": "крекеры"}))
	if legacy.HasPurchaseHistory {
		t.Fatalf("opening has become an independent purchase: %+v", legacy)
	}

	crackerLot, err := store.StockLot(ctx, owner, crackerID)
	if err != nil {
		t.Fatal(err)
	}
	countedAt := crackerLot.ReceivedAt.Add(time.Microsecond)
	consumedAt := countedAt.Add(time.Microsecond)
	component := func(name, id, amount, expected string) map[string]any {
		return map[string]any{"name": name, "stock_debit": map[string]any{
			"lot_id": id, "quantity_milli": amount, "quantity_unit": "g", "expected_remaining_milli": expected,
		}}
	}
	mealArgs := map[string]any{
		"idempotency_key": "eat-combined-meal", "date": consumedAt.Format(time.DateOnly), "name": "Вымышленная порция", "grams": 15,
		"consumed_at": consumedAt.Format(time.RFC3339Nano), "components": []map[string]any{
			component("Намазка", spreadID, "5000", "100000"), component("Крекеры", crackerID, "10000", "20000"),
			{"name": "Неизвестный вес"},
		},
	}
	record := func() mcpComponentStockMealResult {
		t.Helper()
		return decodeStockMealTool[mcpComponentStockMealResult](t, callMCPTool(t, client, recordComponentStockMealTool, mealArgs))
	}
	meal := record()
	if len(meal.Components) != 3 || meal.Components[0].Status != "completed" ||
		meal.Components[1].Status != "completed" || meal.Components[2].Status != "pending" {
		t.Fatalf("one meal should retain independent outcomes: %+v", meal)
	}
	if replay := record(); !reflect.DeepEqual(replay, meal) {
		t.Fatalf("repeat changed receipt: %+v", replay)
	}
	afterMeal := read("", "")
	if afterMeal.Revision == afterOpen.Revision {
		t.Fatal("stock debit did not change revision")
	}
	checkLot("намазка", spreadID, "95000", afterMeal.Revision)
	checkLot("крекеры", crackerID, "10000", afterMeal.Revision)

	finishArgs := map[string]any{"lot_id": crackerID, "idempotency_key": "finish-combined-crackers", "confirmed": true}
	finish := func() nutrition.FinishedStockLot {
		t.Helper()
		return decodeStockMealTool[nutrition.FinishedStockLot](t, callMCPTool(t, client, finishStockLotTool, finishArgs))
	}
	finished := finish()
	if replay := finish(); !reflect.DeepEqual(replay, finished) {
		t.Fatalf("repeat changed finish receipt: %+v", replay)
	}
	afterFinish := read("", "")
	if afterFinish.Revision == afterMeal.Revision || len(afterFinish.Items) != 1 {
		t.Fatalf("finish has not updated stock: %+v", afterFinish)
	}
	if _, created, err := store.CreateStockCount(ctx, owner, nutrition.CreateStockCount{
		Name: crackers.Name, QuantityMilli: new(int64(20000)), QuantityUnit: "g", CountedAt: countedAt,
	}); err != nil || !created {
		t.Fatalf("late count: created=%t err=%v", created, err)
	}
	path := fmt.Sprintf("/v1/meals/%s?revision=%d", meal.Meal.ID, meal.Meal.Revision)
	for range 2 {
		expectStatus(t, request(rest, http.MethodDelete, path, "delete-combined-meal", ""), http.StatusNoContent)
	}
	final := read("", "")
	checkLot("намазка", spreadID, "100000", final.Revision)
	closed := read("крекеры", "")
	if closed.Revision != final.Revision || len(closed.Items) != 0 {
		t.Fatalf("deleted meal resurrected finished stock: %+v", closed)
	}
	observation := read("крекеры", "review")
	if observation.Revision != final.Revision || len(observation.ReviewItems) != 1 ||
		observation.ReviewItems[0].QuantityMilli != "20000" || observation.ReviewItems[0].Source != "physical_count" {
		t.Fatalf("old physical observation must stay separate: %+v", observation)
	}
	exact, err := store.CurrentInventory(ctx, owner, crackers.Name, "g")
	if err != nil || exact.MinQuantityMilli == nil || exact.MaxQuantityMilli == nil ||
		*exact.MinQuantityMilli != 0 || *exact.MaxQuantityMilli != 0 {
		t.Fatalf("late count and deleted meal changed the closed group: %+v err=%v", exact, err)
	}
	expectStockBalance(t, rest, crackerID, 0)
	expectStockBalance(t, rest, spreadID, 100000)
	if replay := openBundle(); !reflect.DeepEqual(replay, opened) {
		t.Fatalf("opening receipt was not stable: %+v", replay)
	}
	if replay := record(); !reflect.DeepEqual(replay, meal) {
		t.Fatalf("meal receipt was not stable: %+v", replay)
	}
	snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(snapshot.Meals) != 0 || snapshot.Cursor != 2 {
		t.Fatalf("stock actions or retries changed diary unexpectedly: %+v", snapshot)
	}
}
