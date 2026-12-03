package httpapi

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestReplaceRecordedStockMealThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/realms/pilot"
	const refineTool = "refine_stock_meal"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "replace-stock", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`,
		issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	scopes := []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{"both": {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes}}
	mcpHandler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mcpHandler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(ctx, server.URL+"/mcp", "both")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	rest := NewHandler(store, testSessions{account: owner})
	purchasedAt := time.Now().UTC().Add(-2 * time.Hour)
	day := purchasedAt.Add(time.Hour).Format(time.DateOnly)
	createLot := func(key, name string) (nutrition.Product, nutrition.StockLot) {
		t.Helper()
		product, err := store.CreateProduct(ctx, owner, name)
		if err != nil {
			t.Fatal(err)
		}
		lot, created, err := store.ReceiveManualStockLot(ctx, owner, key, nutrition.CreateManualStockLot{
			ProductID: product.ID, PurchasedAt: purchasedAt, QuantityMilli: 3000, QuantityUnit: "piece",
		})
		if err != nil || !created {
			t.Fatalf("create fixture lot %s: %+v, created=%t, err=%v", key, lot, created, err)
		}
		return product, lot
	}
	wrongProduct, wrongLot := createLot("vanilla-stock", "Тестовый ванильный йогурт")
	rightProduct, rightLot := createLot("strawberry-stock", "Тестовый клубничный йогурт")
	version := decode[productCompositionResponse](t, request(rest, http.MethodPost,
		"/v1/products/"+rightProduct.ID+"/composition-versions", "strawberry-label", confirmationBody), http.StatusCreated)

	original := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", map[string]any{
		"idempotency_key": "record-wrong-yogurt", "name": wrongProduct.Name, "date": day, "product_id": wrongProduct.ID, "grams": 180,
		"stock_debit": map[string]any{"lot_id": wrongLot.ID, "quantity_milli": "1000", "quantity_unit": "piece"},
	}))
	expectStockBalance(t, rest, wrongLot.ID, 2000)
	expectStockBalance(t, rest, rightLot.ID, 3000)

	debit := map[string]any{"lot_id": rightLot.ID, "quantity_milli": "1000", "quantity_unit": "piece"}
	args := map[string]any{
		"meal_id": original.Meal.ID, "revision": original.Meal.Revision, "product_id": rightProduct.ID,
		"idempotency_key": "replace-wrong-yogurt", "stock_debit": debit,
	}
	expectMCPToolError(t, callMCPTool(t, client, refineTool, args), apiError{Code: "stock_debit_already_completed"})
	expectStockBalance(t, rest, wrongLot.ID, 2000)
	expectStockBalance(t, rest, rightLot.ID, 3000)

	count := decode[nutrition.StockCount](t, request(rest, http.MethodPost, stockCountsPath, "",
		stockCountBody(rightProduct.Name, 3000, "piece", purchasedAt.Add(time.Hour))), http.StatusCreated)
	debit["replace_existing"] = true
	expectMCPToolError(t, callMCPTool(t, client, refineTool, args), apiError{
		Code: "stock_timing_confirmation_required", TimeCount: new(nutrition.StockCountObservation(count)),
	})
	expectStockBalance(t, rest, wrongLot.ID, 2000)
	expectStockBalance(t, rest, rightLot.ID, 3000)
	debit["count_id"], debit["position"] = count.ID, "after"
	result := decodeStockMealTool[refinedStockMeal](t, callMCPTool(t, client, refineTool, args))
	meal := result.Meal
	if meal.ID != original.Meal.ID || meal.Date != day || !meal.RecordedAt.Equal(original.Meal.RecordedAt) ||
		meal.Revision != original.Meal.Revision+1 || meal.Name != rightProduct.Name ||
		meal.ProductID == nil || *meal.ProductID != rightProduct.ID ||
		meal.CompositionVersionID == nil || *meal.CompositionVersionID != version.ID ||
		meal.Grams != original.Meal.Grams || meal.ProteinMg == nil || *meal.ProteinMg != 21600 {
		t.Fatalf("the original meal was not corrected: %+v", meal)
	}
	wantDebit := mcpStockDebitState{Status: "completed", Debit: &mcpStockDebit{
		LotID: rightLot.ID, QuantityMilli: "1000", QuantityUnit: "piece",
	}}
	if !reflect.DeepEqual(result.StockDebit, wantDebit) {
		t.Fatalf("unexpected replacement debit: %+v", result.StockDebit)
	}
	if replay := decodeStockMealTool[refinedStockMeal](t, callMCPTool(t, client, refineTool, args)); !reflect.DeepEqual(replay, result) {
		t.Fatalf("retry returned a different receipt: %+v", replay)
	}
	if _, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeWrite}); err != nil {
		t.Fatal(err)
	}
	expectMCPToolUnavailable(t, client, refineTool, args)

	expectStockBalance(t, rest, wrongLot.ID, 3000)
	expectStockBalance(t, rest, rightLot.ID, 2000)
	mealPath := "/v1/meals/" + meal.ID
	expectMealStockDebit(t, request(rest, http.MethodGet, mealPath+"/stock-debit", "", ""),
		nutrition.StockDebitState{Status: "completed", Debit: &nutrition.StockDebit{
			LotID: rightLot.ID, QuantityMilli: 1000, QuantityUnit: "piece",
		}})
	history := decode[[]nutrition.Meal](t, request(rest, http.MethodGet, mealPath+"/revisions", "", ""), http.StatusOK)
	if !reflect.DeepEqual(history, []nutrition.Meal{original.Meal, meal}) {
		t.Fatalf("expected one new revision: %+v", history)
	}
	summary := decode[nutrition.Summary](t, request(rest, http.MethodGet, "/v1/nutrition/days/"+day, "", ""), http.StatusOK)
	if summary.MealCount != 1 || summary.ProteinCount != 1 || summary.KnownProtein == nil || *summary.KnownProtein != 21600 {
		t.Fatalf("expected one meal with corrected nutrient totals: %+v", summary)
	}
}
