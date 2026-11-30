package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func TestCorrectPurchasedMealAndCompleteStockDebit(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	ctx := t.Context()
	const (
		name    = "Тестовый йогурт Север"
		mealDay = "2025-02-02"
	)
	encode := func(value any) string {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	identity := &nutrition.ProductIdentity{GTIN: "036000291452", Variant: &nutrition.ProductVariant{
		Brand: "Север", Name: "Йогурт натуральный", PackageQuantityMilli: 180_000, PackageUnit: "g",
	}}
	product := decode[nutrition.Product](t, request(handler, http.MethodPost, "/v1/products", "",
		encode(nutrition.CreateProduct{Name: name, Identity: identity})), http.StatusCreated)
	boughtAt := time.Date(2025, 1, 31, 12, 0, 0, 0, time.UTC)
	var lots [2]nutrition.StockLot
	for i := range lots {
		receipt := decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "",
			encode(nutrition.CreateReceipt{
				FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "1", FD: strconv.Itoa(i + 1), FP: "3"},
				PurchasedAt:    boughtAt.AddDate(0, 0, i),
				Items: []nutrition.ReceiptItem{{
					Name: name, Identity: identity, QuantityMilli: 1000, QuantityUnit: "piece",
				}},
			})), http.StatusCreated)
		if len(receipt.Items) != 1 || receipt.Items[0].ProductID == nil || *receipt.Items[0].ProductID != product.ID {
			t.Fatalf("receipt did not link the item to the known product: %+v", receipt.Items)
		}
		lots[i] = decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "",
			stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	}
	resolution := decode[nutrition.PurchasedProductResolution](t, request(handler, http.MethodGet,
		purchasedProductsPath+"?q="+url.QueryEscape(name+" 180 г"), "", ""), http.StatusOK)
	if resolution.Status != "matched" || resolution.ProductID != product.ID || len(resolution.Candidates) != 1 {
		t.Fatalf("both historical receipts should identify the same product: %+v", resolution)
	}

	inventoryPath := currentInventoryPath(name, "piece")
	count := decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "",
		stockCountBody(name, 2000, "piece", lots[1].ReceivedAt)), http.StatusCreated)
	expectCurrentInventory(t, request(handler, http.MethodGet, inventoryPath, "", ""),
		"confirmed", new(int64(2000)), new(int64(2000)), new(int64(2000)), &count)

	const createOperation = "estimate-purchased-package"
	body := fmt.Sprintf(`{"name":%q,"date":%q,"grams":150,"product_id":%q,
		"protein_estimate":{"protein_mg_per_100g":8000,"source_url":"https://example.test/estimate"},
		"stock_debit_pending_reason":"lot_unknown"}`, name, mealDay, resolution.ProductID)
	meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", createOperation, body), http.StatusCreated)
	mealPath := "/v1/meals/" + meal.ID
	debitPath := mealPath + "/stock-debit"
	pending := nutrition.StockDebitState{Status: "pending", Reason: "lot_unknown"}
	expectMealStockDebit(t, request(handler, http.MethodGet, debitPath, "", ""), pending)
	for _, lot := range lots {
		expectStockBalance(t, handler, lot.ID, 1000)
	}
	if meal.Date != mealDay || meal.RecordedAt.IsZero() || meal.Revision != 1 ||
		!reflect.DeepEqual(meal.EstimatedProteinMg, &nutrition.AmountRange{Min: 12000, Max: 12000}) {
		t.Fatalf("unexpected initial estimate: %+v", meal)
	}

	key := syntheticMCPToken(mcpWriteTokenPrefix)
	hash := sha256.Sum256([]byte(key))
	server := httptest.NewServer(NewMealMCPHandler(store, owner, nil, &hash))
	t.Cleanup(server.Close)
	client, err := mealMCPClient(ctx, server.URL, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	args := correctionArguments(meal.ID, 180, meal.Revision, "confirm-package-grams")
	corrected := callMCPTool(t, client, "correct_meal_portion", args)
	if corrected.IsError {
		t.Fatalf("MCP correction rejected: %+v", corrected)
	}
	replayed := callMCPTool(t, client, "correct_meal_portion", args)
	if replayed.IsError || !reflect.DeepEqual(replayed.StructuredContent, corrected.StructuredContent) {
		t.Fatalf("MCP replay changed the correction: %+v", replayed)
	}
	expectMealStockDebit(t, request(handler, http.MethodGet, debitPath, "", ""), pending)

	version := decode[productCompositionResponse](t, request(handler, http.MethodPost,
		"/v1/products/"+product.ID+"/composition-versions", "confirm-package-label", confirmationBody), http.StatusCreated)
	updated := decode[nutrition.Meal](t, request(handler, http.MethodGet, mealPath, "", ""), http.StatusOK)
	if updated.ID != meal.ID || updated.Date != mealDay || !updated.RecordedAt.Equal(meal.RecordedAt) ||
		updated.Revision != 3 || updated.Grams != 180 || updated.EstimatedProteinMg != nil ||
		updated.ProductID == nil || *updated.ProductID != product.ID ||
		updated.CompositionVersionID == nil || *updated.CompositionVersionID != version.ID ||
		updated.ProteinMg == nil || *updated.ProteinMg != 21600 {
		t.Fatalf("known composition did not update the existing corrected meal: %+v", updated)
	}
	day := decode[nutrition.Summary](t, request(handler, http.MethodGet, "/v1/nutrition/days/"+mealDay, "", ""), http.StatusOK)
	if day.MealCount != 1 || day.ProteinCount != 1 || day.KnownProtein == nil || *day.KnownProtein != 21600 ||
		day.EstimatedProteinMg != nil || !reflect.DeepEqual(day.TotalProteinMg, &nutrition.AmountRange{Min: 21600, Max: 21600}) {
		t.Fatalf("the day should contain one meal with confirmed protein: %+v", day)
	}
	beforeDebit := decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if beforeDebit.Cursor != 3 || !reflect.DeepEqual(beforeDebit.Meals, []nutrition.Meal{updated}) {
		t.Fatalf("expected one meal and two updates: %+v", beforeDebit)
	}

	// Choosing a product never chooses between its lots. Explicitly confirm the second lot.
	debit := nutrition.StockDebitState{Status: "completed", Debit: &nutrition.StockDebit{
		LotID: lots[1].ID, QuantityMilli: 1000, QuantityUnit: "piece",
	}}
	debitBody := completeDebitBody(lots[1].ID, 1000, "piece")
	expectMealStockDebit(t, request(handler, http.MethodPut, debitPath, "", debitBody), debit)
	expectStockBalance(t, handler, lots[0].ID, 1000)
	expectStockBalance(t, handler, lots[1].ID, 0)
	var debitedAt time.Time
	if err := pool.QueryRow(ctx, `SELECT debited_at FROM meal_stock_debits
		WHERE account_id = $1 AND meal_id = $2`, owner, meal.ID).Scan(&debitedAt); err != nil {
		t.Fatal(err)
	}
	if !debitedAt.After(count.CountedAt) {
		t.Fatalf("the debit confirmation should occur after the first physical count: debit %v, count %v", debitedAt, count.CountedAt)
	}
	// A civil meal date alone does not establish when the physical stock left the lot.
	expectCurrentInventory(t, request(handler, http.MethodGet, inventoryPath, "", ""),
		"calculated", new(int64(1000)), new(int64(2000)), new(int64(1000)), &count)
	laterCount := decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "",
		stockCountBody(name, 1000, "piece", time.Now())), http.StatusCreated)
	if !laterCount.CountedAt.After(debitedAt) {
		t.Fatalf("the later count should include the debit: debit %v, count %v", debitedAt, laterCount.CountedAt)
	}
	expectMealStockDebit(t, request(handler, http.MethodPut, debitPath, "", debitBody), debit)
	expectStockError(t, request(handler, http.MethodPut, debitPath, "", completeDebitBody(lots[0].ID, 1000, "piece")),
		http.StatusConflict, "stock_debit_already_completed", "")
	expectMealStockDebit(t, request(handler, http.MethodGet, debitPath, "", ""), debit)
	expectCurrentInventory(t, request(handler, http.MethodGet, inventoryPath, "", ""),
		"confirmed", new(int64(1000)), new(int64(1000)), new(int64(1000)), &laterCount)
	expectStockBalance(t, handler, lots[0].ID, 1000)
	expectStockBalance(t, handler, lots[1].ID, 0)

	initialReceipt := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", createOperation, body), http.StatusCreated)
	after := decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if !reflect.DeepEqual(initialReceipt, meal) || !reflect.DeepEqual(after, beforeDebit) {
		t.Fatalf("stock confirmation or retry changed food history: create %+v, snapshot %+v", initialReceipt, after)
	}
	var activeDebits int
	var replayedAt time.Time
	if err := pool.QueryRow(ctx, `SELECT count(*), max(debited_at) FROM meal_stock_debits
		WHERE account_id = $1 AND restored_at IS NULL`, owner).Scan(&activeDebits, &replayedAt); err != nil {
		t.Fatal(err)
	}
	if activeDebits != 1 || !replayedAt.Equal(debitedAt) {
		t.Fatalf("expected one debit with its original confirmation time: rows=%d, time=%v", activeDebits, replayedAt)
	}
}
