package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestRecordComponentStockMealThroughOAuthMCP(t *testing.T) {
	testRecordComponentStockMealThroughOAuthMCP(t, false)
}

func TestDeletingComponentStockMealPreservesFinishedLot(t *testing.T) {
	testRecordComponentStockMealThroughOAuthMCP(t, true)
}

func testRecordComponentStockMealThroughOAuthMCP(t *testing.T, finishLot bool) {
	t.Helper()
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/realms/pilot"
	const initial = int64(500000)
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "component-meal-client", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`,
		issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{"both": {
		Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes,
	}}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(ctx, server.URL+"/mcp", "both")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	now := time.Now().UTC()
	makeLot := func(key, name string) nutrition.StockLot {
		t.Helper()
		product, err := store.CreateProduct(ctx, owner, name)
		if err != nil {
			t.Fatal(err)
		}
		lot, created, err := store.ReceiveManualStockLot(ctx, owner, key, nutrition.CreateManualStockLot{
			ProductID: product.ID, PurchasedAt: now.Add(-time.Hour), QuantityMilli: initial, QuantityUnit: "g",
		})
		if err != nil || !created {
			t.Fatalf("seed %s: created=%t, err=%v", name, created, err)
		}
		return lot
	}
	oats := makeLot("buy-oats", "Тестовые хлопья")
	berries := makeLot("buy-berries", "Тестовая черника")
	yogurt := makeLot("buy-yogurt", "Тестовый йогурт")
	component := func(name string, lot nutrition.StockLot, quantity, expected int64) map[string]any {
		return map[string]any{"name": name, "stock_debit": map[string]any{
			"lot_id": lot.ID, "quantity_milli": fmt.Sprint(quantity), "quantity_unit": "g",
			"expected_remaining_milli": fmt.Sprint(expected),
		}}
	}
	countedAt := oats.ReceivedAt.Add(time.Microsecond)
	consumedAt := countedAt.Add(time.Microsecond)
	args := map[string]any{
		"idempotency_key": "mixed-component-meal", "date": now.Format(time.DateOnly), "name": "Тестовая овсянка", "grams": 300,
		"consumed_at": consumedAt.Format(time.RFC3339Nano),
		"components": []map[string]any{
			component("Хлопья", oats, 80000, initial),
			component("Черника", berries, 40000, initial),
			component("Йогурт", yogurt, 180000, initial-1000),
			{"name": "Корица"},
		},
	}
	check := func() checkedComponentStockMeal {
		t.Helper()
		return decodeStockMealTool[checkedComponentStockMeal](t, callMCPTool(t, client, checkComponentStockMealTool, args))
	}
	if before := check(); before.Status != "unconfirmed" || before.Recording != nil {
		t.Fatalf("check before recording = %+v", before)
	}
	record := func() mcpComponentStockMealResult {
		t.Helper()
		return decodeStockMealTool[mcpComponentStockMealResult](t, callMCPTool(t, client, recordComponentStockMealTool, args))
	}
	result := record()
	if result.Meal.ID == "" || result.Meal.Name != "Тестовая овсянка" || result.Meal.Grams != 300 || result.Meal.Revision != 1 {
		t.Fatalf("unexpected meal: %+v", result.Meal)
	}
	wantComponents := []mcpComponentStockMealOutcome{
		{Name: "Хлопья", mcpStockDebitState: mcpStockDebitState{Status: "completed", Debit: &mcpStockDebit{
			LotID: oats.ID, QuantityMilli: "80000", QuantityUnit: "g",
		}}},
		{Name: "Черника", mcpStockDebitState: mcpStockDebitState{Status: "completed", Debit: &mcpStockDebit{
			LotID: berries.ID, QuantityMilli: "40000", QuantityUnit: "g",
		}}},
		{Name: "Йогурт", mcpStockDebitState: mcpStockDebitState{Status: "pending", Reason: "stock_needs_check"}},
		{Name: "Корица", mcpStockDebitState: mcpStockDebitState{Status: "pending", Reason: "quantity_unknown"}},
	}
	if !reflect.DeepEqual(result.Components, wantComponents) {
		t.Fatalf("ingredient outcomes = %+v, want %+v", result.Components, wantComponents)
	}

	rest := NewHandler(store, testSessions{account: owner})
	assertBalances := func(oatsRemaining, berriesRemaining int64) {
		t.Helper()
		expectStockBalance(t, rest, oats.ID, oatsRemaining)
		expectStockBalance(t, rest, berries.ID, berriesRemaining)
		expectStockBalance(t, rest, yogurt.ID, initial)
	}
	assertBalances(initial-80000, initial-40000)
	if confirmed := check(); confirmed.Status != "confirmed" || !reflect.DeepEqual(confirmed.Recording, &result) {
		t.Fatalf("check after recording = %+v", confirmed)
	}
	if replay := record(); !reflect.DeepEqual(replay, result) {
		t.Fatalf("exact replay = %+v, want original %+v", replay, result)
	}
	assertBalances(initial-80000, initial-40000)
	snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if snapshot.Cursor != 1 || !reflect.DeepEqual(snapshot.Meals, []nutrition.Meal{result.Meal}) {
		t.Fatalf("expected one recorded meal and one event after replay: %+v", snapshot)
	}

	wantClosedBalance := initial - 80000
	if finishLot {
		finishArgs := map[string]any{"lot_id": oats.ID, "idempotency_key": "finish-oats", "confirmed": true}
		finish := func() nutrition.FinishedStockLot {
			t.Helper()
			return decodeStockMealTool[nutrition.FinishedStockLot](t, callMCPTool(t, client, finishStockLotTool, finishArgs))
		}
		finished := finish()
		if replay := finish(); finished.LotID != oats.ID || finished.FinishedAt.IsZero() || !reflect.DeepEqual(replay, finished) {
			t.Fatalf("finish and replay must identify the same lot: %+v, %+v", finished, replay)
		}
		wantClosedBalance = 0
		assertBalances(wantClosedBalance, initial-40000)
		if current := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK); !reflect.DeepEqual(current, snapshot) {
			t.Fatalf("stock finish must preserve diary: %+v, want %+v", current, snapshot)
		}
	}

	if _, created, err := store.CreateStockCount(ctx, owner, nutrition.CreateStockCount{
		Name: "Тестовые хлопья", QuantityMilli: new(initial), QuantityUnit: "g", CountedAt: countedAt,
	}); err != nil || !created {
		t.Fatalf("add later-entered count: created=%t, err=%v", created, err)
	}
	assertCountBalance := func(want int64) {
		t.Helper()
		got, err := store.CurrentInventory(ctx, owner, "Тестовые хлопья", "g")
		if err != nil || got.MinQuantityMilli == nil || got.MaxQuantityMilli == nil ||
			*got.MinQuantityMilli != want || *got.MaxQuantityMilli != want {
			t.Fatalf("current balance after count = %+v, want %d, err=%v", got, want, err)
		}
	}
	assertCountBalance(wantClosedBalance)

	if !finishLot {
		wantClosedBalance = initial
	}

	deletePath := "/v1/meals/" + result.Meal.ID + "?revision=1"
	for range 2 {
		expectStatus(t, request(rest, http.MethodDelete, deletePath, "remove-mixed-meal", ""), http.StatusNoContent)
		assertBalances(wantClosedBalance, initial)
		assertCountBalance(wantClosedBalance)
	}
	after := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(after.Meals) != 0 || after.Cursor != 2 {
		t.Fatalf("expected one deletion event and no live meals: %+v", after)
	}
}

func TestStockAliasAndConflictingLabelThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/realms/pilot"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "stock-alias-client", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`, issuer, binding.Subject, owner); err != nil {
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
	client, err := mealMCPClient(ctx, server.URL+"/mcp", "both")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	at := time.Now().Add(-time.Hour)
	makeLot := func(key, name, flavor string, bought time.Time) nutrition.StockLot {
		t.Helper()
		product, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{Name: name, Identity: &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{Brand: "Проба", Name: flavor, PackageUnit: "ml", PackageQuantityMilli: 450000}}})
		if err != nil {
			t.Fatal(err)
		}
		lot, created, err := store.ReceiveManualStockLot(ctx, owner, key, nutrition.CreateManualStockLot{ProductID: product.ID, PurchasedAt: bought, QuantityMilli: 2000, QuantityUnit: "piece"})
		if err != nil || !created {
			t.Fatalf("lot %s: %v", name, err)
		}
		return lot
	}
	old := makeLot("old", "Тестовый энергетик зеро", "Ягода Zero", at)
	conflict := makeLot("conflict", "Тестовый энергетик вишневый без сахара", "Вишня с сахаром", at)
	countedAt := old.ReceivedAt.Add(time.Microsecond)
	if _, created, err := store.CreateStockCount(ctx, owner, nutrition.CreateStockCount{Name: "Тестовый энергетик без сахара", QuantityUnit: "piece", QuantityMilli: new(int64(0)), CountedAt: countedAt}); err != nil || !created {
		t.Fatalf("count: %v", err)
	}
	// The fresh purchase was bought and received after the count.
	fresh := makeLot("fresh", "Тестовый энергетик цитрусовый зеро", "Цитрус Zero", time.Now())
	resolve := func(query string) nutrition.CurrentStockResolution {
		return decodeStockMealTool[nutrition.CurrentStockResolution](t, callMCPTool(t, client, "resolve_current_stock", map[string]any{"query": query}))
	}
	for _, query := range []string{"энергетик", "энергетик без сахара", "энергетик зеро"} {
		got := resolve(query)
		if len(got.Candidates) != 1 || len(got.Candidates[0].Lots) != 1 || got.Candidates[0].Lots[0].LotID != fresh.ID || len(got.HistoricalLots) != 0 {
			t.Fatalf("%s: only fresh lot expected: %+v", query, got)
		}
	}
	component := func(name string, lot nutrition.StockLot) map[string]any {
		return map[string]any{"name": name, "stock_debit": map[string]any{"lot_id": lot.ID, "quantity_milli": "1000", "quantity_unit": "piece", "expected_remaining_milli": "2000"}}
	}
	args := map[string]any{"idempotency_key": "mixed-alias-meal", "date": time.Now().Format(time.DateOnly), "name": "Тестовые напитки", "grams": 300, "components": []map[string]any{component("Старый", old), component("Конфликт", conflict), component("Свежий", fresh)}}
	record := func() mcpComponentStockMealResult {
		return decodeStockMealTool[mcpComponentStockMealResult](t, callMCPTool(t, client, recordComponentStockMealTool, args))
	}
	got := record()
	if got.Meal.ID == "" || len(got.Components) != 3 || !slices.Equal([]string{got.Components[0].Status, got.Components[1].Status, got.Components[2].Status}, []string{"pending", "pending", "completed"}) {
		t.Fatalf("mixed results: %+v", got)
	}
	if again := record(); !reflect.DeepEqual(got, again) {
		t.Fatalf("replay changed: %+v", again)
	}
	rest := NewHandler(store, testSessions{account: owner})
	expectStockBalance(t, rest, old.ID, 2000)
	expectStockBalance(t, rest, conflict.ID, 2000)
	expectStockBalance(t, rest, fresh.ID, 1000)
	snap := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if snap.Cursor != 1 || len(snap.Meals) != 1 || snap.Meals[0].ID != got.Meal.ID {
		t.Fatalf("unexpected snapshot %+v", snap)
	}
}
