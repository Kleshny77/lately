package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func TestPreparationPortionCorrectionAndDirectMealKeepDistinctDebits(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	rest := NewHandler(store, testSessions{account: owner})

	const ingredient = "Тестовая смесь овощей"
	const initial, cooked, direct = int64(500000), int64(120000), int64(80000)
	receipt, _, err := store.CreateReceipt(t.Context(), owner, nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "1", FD: "2", FP: "3"},
		PurchasedAt:    time.Now().Add(-time.Hour),
		Items:          []nutrition.ReceiptItem{{Name: ingredient, QuantityMilli: initial, QuantityUnit: "g"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	lot := decode[nutrition.StockLot](t, request(rest, http.MethodPost, lotsPath, "",
		stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	assertBalance := func(want int64) {
		t.Helper()
		expectStockBalance(t, rest, lot.ID, want)
		view := decode[nutrition.CurrentInventory](t,
			request(rest, http.MethodGet, currentInventoryPath(ingredient, "g"), "", ""), http.StatusOK)
		expected := nutrition.CurrentInventory{Status: "calculated", Name: ingredient, QuantityUnit: "g",
			MinQuantityMilli: &want, MaxQuantityMilli: &want, RecipeAvailableMilli: &want}
		if !reflect.DeepEqual(view, expected) {
			t.Fatalf("current inventory for %q = %+v, want %d milligrams", ingredient, view, want)
		}
	}
	assertBalance(initial)

	cookBody := preparedBatchBody(t, "Тестовое рагу", new(240),
		nutrition.StockDebit{LotID: lot.ID, QuantityMilli: cooked, QuantityUnit: "g"})
	cook := func() nutrition.PreparedBatch {
		t.Helper()
		return decode[nutrition.PreparedBatch](t, request(rest, http.MethodPost, preparedBatchesPath, "cook-stew", cookBody), http.StatusCreated)
	}
	batch := cook()
	assertBalance(initial - cooked)
	before := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if before.Cursor != 0 || len(before.Meals) != 0 {
		t.Fatalf("preparation should not record a meal: %+v", before)
	}

	portions := preparedBatchesPath + "/" + batch.ID + "/portions"
	eat := func(operation string) nutrition.Meal {
		t.Helper()
		return decode[nutrition.Meal](t, request(rest, http.MethodPost, portions, operation,
			preparedPortionBody("whole", 1, 4)), http.StatusCreated)
	}
	first, second := eat("first-portion"), eat("second-portion")
	if first.ID == second.ID || first.Grams != 60 || second.Grams != 60 {
		t.Fatalf("expected two distinct 60 g portions, got %+v and %+v", first, second)
	}
	expectPreparedBatchFraction(t, rest, batch.ID, 1, 2)
	assertBalance(initial - cooked)

	server := httptest.NewServer(newMealMCPTransport(store, func(context.Context) string { return owner }, false, true, true, ""))
	t.Cleanup(server.Close)
	client, err := mealMCPClient(t.Context(), server.URL, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	args := map[string]any{"meal_id": first.ID, "revision": 1, "grams": 30, "idempotency_key": "correct-stew"}
	correct := func() nutrition.Meal {
		t.Helper()
		return decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, preparedCorrectionTool, args))
	}
	corrected := correct()
	if corrected.ID != first.ID || corrected.Revision != 2 || corrected.Grams != 30 {
		t.Fatalf("wrong correction: %+v", corrected)
	}
	expectPreparedBatchFraction(t, rest, batch.ID, 5, 8)
	assertBalance(initial - cooked)
	if !reflect.DeepEqual(cook(), batch) || !reflect.DeepEqual(eat("first-portion"), first) ||
		!reflect.DeepEqual(eat("second-portion"), second) || !reflect.DeepEqual(correct(), corrected) {
		t.Fatal("an exact repeat changed its original receipt")
	}
	assertBalance(initial - cooked)

	directArgs := map[string]any{
		"idempotency_key": "direct-vegetables", "date": first.Date, "name": "Тестовая яичница с овощами", "grams": 180,
		"stock_debit": map[string]any{"lot_id": lot.ID, "quantity_milli": fmt.Sprint(direct), "quantity_unit": "g"},
	}
	record := func() recordedStockMeal {
		t.Helper()
		return decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, client, "record_stock_meal", directArgs))
	}
	recorded := record()
	assertBalance(initial - cooked - direct)
	if !reflect.DeepEqual(record(), recorded) {
		t.Fatal("direct meal retry changed its receipt")
	}
	assertBalance(initial - cooked - direct)
	expectPreparedBatchFraction(t, rest, batch.ID, 5, 8)
	revisions := decode[[]nutrition.Meal](t, request(rest, http.MethodGet, "/v1/meals/"+first.ID+"/revisions", "", ""), http.StatusOK)
	snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if !reflect.DeepEqual(revisions, []nutrition.Meal{first, corrected}) || snapshot.Cursor != 4 || len(snapshot.Meals) != 3 {
		t.Fatalf("unexpected history after retries: revisions=%+v snapshot=%+v", revisions, snapshot)
	}
}
