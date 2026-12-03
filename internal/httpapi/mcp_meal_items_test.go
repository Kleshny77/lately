package httpapi

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestRecordMealItemsThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/realms/pilot"
	const tool = "record_meal_items"
	const day = "2025-02-02"
	const cheeseDay = "2025-02-01"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "meal-items-client", Resource: resource}
	if _, err := pool.Exec(ctx, "INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)", issuer, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	fullScope := []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, fullScope); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{}
	for token, scopes := range map[string][]string{
		"both": fullScope, "meals": {mcpauth.ScopeWrite}, "stock": {mcpauth.ScopeInventoryWrite},
	} {
		verifier[token] = mcpauth.Principal{Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes}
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
	client := connect("both")

	product, err := store.CreateProduct(ctx, owner, "Тестовый йогурт")
	if err != nil {
		t.Fatal(err)
	}
	lot, created, err := store.ReceiveManualStockLot(ctx, owner, "yogurt-lot", nutrition.CreateManualStockLot{
		ProductID: product.ID, PurchasedAt: time.Now().Add(-time.Hour), QuantityMilli: 2000, QuantityUnit: "piece",
	})
	if err != nil || !created {
		t.Fatalf("could not create fixture lot: %+v: %v", lot, err)
	}

	rest := NewHandler(store, testSessions{account: owner})
	expectMealCount := func(wantOnDay, wantOnCheeseDay int) {
		t.Helper()
		snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
		summary := decode[nutrition.Summary](t, request(rest, http.MethodGet, "/v1/nutrition/days/"+day, "", ""), http.StatusOK)
		cheeseSummary := decode[nutrition.Summary](t, request(rest, http.MethodGet, "/v1/nutrition/days/"+cheeseDay, "", ""), http.StatusOK)
		want := wantOnDay + wantOnCheeseDay
		if snapshot.Cursor != int64(want) || len(snapshot.Meals) != want ||
			summary.MealCount != int64(wantOnDay) || cheeseSummary.MealCount != int64(wantOnCheeseDay) {
			t.Fatalf("want %d meals on %s and %d on %s: %+v, %+v, %+v", wantOnDay, day, wantOnCheeseDay, cheeseDay, snapshot, summary, cheeseSummary)
		}
	}
	recording := func(key, name string, grams int) map[string]any {
		return map[string]any{"idempotency_key": key, "name": name, "date": day, "grams": grams}
	}
	wrapRecording := func(recording map[string]any) map[string]any { return map[string]any{"recording": recording} }
	needsGrams := func(key, name, date string) map[string]any {
		return map[string]any{"needs_grams": map[string]any{"idempotency_key": key, "name": name, "date": date}}
	}
	batch := func(items ...map[string]any) map[string]any { return map[string]any{"items": items} }
	stockYogurt := func(key, quantity string) map[string]any {
		item := recording(key, product.Name, 180)
		item["product_id"] = product.ID
		item["stock_debit"] = map[string]any{"lot_id": lot.ID, "quantity_milli": quantity, "quantity_unit": "piece"}
		return wrapRecording(item)
	}
	call := func(args map[string]any) []mealItemResult {
		t.Helper()
		return decodeStockMealTool[recordMealItemsResult](t, callMCPTool(t, client, tool, args)).Items
	}

	eggs := wrapRecording(recording("eggs", "Два яйца", 100))
	original := batch(stockYogurt("yogurt", "1000"), eggs, needsGrams("cheese", "Сыр", cheeseDay))
	for _, token := range []string{"meals", "stock"} {
		expectMCPToolUnavailable(t, connect(token), tool, original)
	}

	duplicate := batch(stockYogurt("duplicate-key", "1000"), needsGrams("duplicate-key", "Сыр", cheeseDay))
	if result := callMCPTool(t, client, tool, duplicate); !result.IsError {
		t.Fatalf("duplicate item keys should reject the batch: %+v", result)
	}
	invalidDate := batch(stockYogurt("valid-first", "1000"), needsGrams("invalid-date", "Сыр", "2025-02-30"))
	expectMCPToolError(t, callMCPTool(t, client, tool, invalidDate), apiError{Code: "invalid_request", Field: "items[1].needs_grams.date"})
	expectMealCount(0, 0)
	expectStockBalance(t, rest, lot.ID, 2000)

	initial := call(original)
	if len(initial) != 3 || initial[0].IdempotencyKey != "yogurt" || initial[0].Status != "recorded" ||
		initial[0].Recording == nil || initial[0].Recording.Meal.Grams != 180 || initial[0].Recording.StockDebit.Status != "completed" ||
		initial[1].IdempotencyKey != "eggs" || initial[1].Status != "recorded" || initial[1].Recording == nil ||
		initial[1].Recording.Meal.Grams != 100 || initial[1].Recording.StockDebit.Status != "not_requested" ||
		initial[2] != (mealItemResult{IdempotencyKey: "cheese", Name: "Сыр", Date: cheeseDay, Status: "needs_grams"}) {
		t.Fatalf("unexpected result for the original items: %+v", initial)
	}
	expectMealCount(2, 0)
	expectStockBalance(t, rest, lot.ID, 1000)

	clarifiedItem := recording(initial[2].IdempotencyKey, initial[2].Name, 30)
	clarifiedItem["date"] = initial[2].Date
	clarification := batch(wrapRecording(clarifiedItem))
	cheese := call(clarification)
	if len(cheese) != 1 || cheese[0].IdempotencyKey != "cheese" || cheese[0].Status != "recorded" ||
		cheese[0].Date != cheeseDay || cheese[0].Recording == nil ||
		cheese[0].Recording.Meal.Grams != 30 || cheese[0].Recording.Meal.Date != cheeseDay {
		t.Fatalf("expected just the clarified cheese: %+v", cheese)
	}
	if replay := call(original); len(replay) != 3 || !reflect.DeepEqual(replay[:2], initial[:2]) {
		t.Fatalf("the original entries changed on replay: %+v", replay)
	}
	if replay := call(clarification); !reflect.DeepEqual(replay, cheese) {
		t.Fatalf("the clarified entry changed on replay: %+v", replay)
	}
	expectMealCount(2, 1)
	expectStockBalance(t, rest, lot.ID, 1000)

	partial := call(batch(stockYogurt("too-much-yogurt", "2000"), wrapRecording(recording("more-eggs", "Два яйца", 100))))
	if len(partial) != 2 || partial[0].IdempotencyKey != "too-much-yogurt" || partial[0].Status != "rejected" ||
		partial[0].Recording != nil || partial[0].Error == nil || partial[0].Error.Code != "insufficient_stock" ||
		partial[1].IdempotencyKey != "more-eggs" || partial[1].Status != "recorded" || partial[1].Recording == nil ||
		partial[1].Recording.Meal.ID == initial[1].Recording.Meal.ID {
		t.Fatalf("the rejected item must leave the next independently keyed meal intact: %+v", partial)
	}
	expectMealCount(3, 1)
	expectStockBalance(t, rest, lot.ID, 1000)

	// Force a database error outside normal domain validation in this fixture.
	if _, err := pool.Exec(ctx, "ALTER TABLE meals ADD CHECK (name <> 'Failed fixture insert')"); err != nil {
		t.Fatal(err)
	}
	failed := call(batch(wrapRecording(recording("unknown-result", "Failed fixture insert", 50))))
	if len(failed) != 1 || failed[0].Status != "unconfirmed" || failed[0].Recording != nil ||
		failed[0].Error == nil || failed[0].Error.Code != "storage_error" {
		t.Fatalf("storage error should leave the item unconfirmed: %+v", failed)
	}
	expectMealCount(3, 1)

	if err := grants.Revoke(ctx, owner, binding); err != nil {
		t.Fatal(err)
	}
	rpc := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"record_meal_items","arguments":{"items":[]}}}`
	expectStatus(t, requestWithToken(handler, "both", http.MethodPost, resource, "", rpc), http.StatusUnauthorized)
}
