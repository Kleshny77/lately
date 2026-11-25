package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func pendingMealBody(reason string) string {
	return fmt.Sprintf(`{"name":"Тестовый творог","date":"2026-11-24","grams":180,"protein_mg_per_100g":12000,"stock_debit_pending_reason":%q}`, reason)
}

func completeDebitBody(lotID string, quantity int64, unit string) string {
	return fmt.Sprintf(`{"lot_id":%q,"quantity_milli":%d,"quantity_unit":%q}`, lotID, quantity, unit)
}

func expectMealStockDebit(t *testing.T, response *httptest.ResponseRecorder, want nutrition.StockDebitState) {
	t.Helper()
	if got := decode[nutrition.StockDebitState](t, response, http.StatusOK); !reflect.DeepEqual(got, want) {
		t.Fatalf("debit response = %s, want status=%q reason=%q debit=%+v", response.Body, want.Status, want.Reason, want.Debit)
	}
}

func TestDeferredStockDebitLifecycle(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	purchasedAt := time.Now().Add(-time.Hour)
	receipt := stockTestReceipt(t, handler, purchasedAt)
	otherReceipt := stockTestReceipt(t, other, purchasedAt)
	lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	otherLot := decode[nutrition.StockLot](t, request(other, http.MethodPost, lotsPath, "", stockReceiptBody(otherReceipt.ID, 1)), http.StatusCreated)

	body := pendingMealBody("lot_unknown")
	invalidReason := request(handler, http.MethodPost, "/v1/meals", "defer-stock", pendingMealBody("other"))
	expectStockError(t, invalidReason, http.StatusBadRequest, "invalid_request", "stock_debit_pending_reason")
	conflicting := strings.TrimSuffix(body, "}") + `,"stock_debit":` + completeDebitBody(lot.ID, 2000, "piece") + "}"
	expectStockError(t, request(handler, http.MethodPost, "/v1/meals", "defer-stock", conflicting),
		http.StatusBadRequest, "invalid_request", "stock_debit_pending_reason")

	created := request(handler, http.MethodPost, "/v1/meals", "defer-stock", body)
	meal := decode[nutrition.Meal](t, created, http.StatusCreated)
	replay := request(handler, http.MethodPost, "/v1/meals", "defer-stock", body)
	expectStatus(t, replay, http.StatusCreated)
	if replay.Body.String() != created.Body.String() || replay.Header().Get("Location") != created.Header().Get("Location") {
		t.Fatalf("deferred meal changed on replay: %s", replay.Body)
	}
	expectStockError(t, request(handler, http.MethodPost, "/v1/meals", "defer-stock", pendingMealBody("unit_unknown")),
		http.StatusConflict, "operation_id_reused", "")
	if meal.Grams != 180 || meal.ProteinMg == nil || *meal.ProteinMg != 21600 || meal.Revision != 1 {
		t.Fatalf("deferring stock changed the meal: %+v", meal)
	}
	summary := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK)
	if summary.MealCount != 1 || summary.ProteinCount != 1 || summary.KnownProtein == nil || *summary.KnownProtein != 21600 {
		t.Fatalf("meal not included in the day totals: %+v", summary)
	}
	mealPath := "/v1/meals/" + meal.ID
	debitPath := mealPath + "/stock-debit"
	pending := nutrition.StockDebitState{Status: "pending", Reason: "lot_unknown"}
	expectMealStockDebit(t, request(handler, http.MethodGet, debitPath, "", ""), pending)
	expectStockBalance(t, handler, lot.ID, 2000)

	before, err := store.Snapshot(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	debitBody := completeDebitBody(strings.ToUpper(lot.ID), 2000, "piece")
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		expectStockError(t, requestWithToken(handler, "", method, debitPath, "", debitBody),
			http.StatusUnauthorized, "unauthorized", "")
		expectStockError(t, request(other, method, debitPath, "", debitBody), http.StatusNotFound, "meal_not_found", "")
		expectStockError(t, request(handler, method, "/v1/meals/invalid/stock-debit", "", debitBody),
			http.StatusNotFound, "meal_not_found", "")
		expectStockError(t, request(handler, method, "/v1/meals/ac287016-4f2b-4b15-8b44-80394af36c33/stock-debit", "", debitBody),
			http.StatusNotFound, "meal_not_found", "")
	}
	for _, test := range []struct {
		body   string
		status int
		code   string
		field  string
	}{
		{`{}`, http.StatusBadRequest, "invalid_request", "lot_id"},
		{completeDebitBody(lot.ID, 0, "piece"), http.StatusBadRequest, "invalid_request", "quantity_milli"},
		{completeDebitBody(lot.ID, 1000, "kg"), http.StatusBadRequest, "invalid_request", "quantity_unit"},
		{completeDebitBody(lot.ID, 1000, "g"), http.StatusConflict, "stock_unit_mismatch", ""},
		{completeDebitBody(lot.ID, 2001, "piece"), http.StatusConflict, "insufficient_stock", ""},
		{completeDebitBody(otherLot.ID, 1000, "piece"), http.StatusNotFound, "stock_lot_not_found", ""},
		{completeDebitBody("ac287016-4f2b-4b15-8b44-80394af36c33", 1000, "piece"), http.StatusNotFound, "stock_lot_not_found", ""},
	} {
		expectStockError(t, request(handler, http.MethodPut, debitPath, "", test.body), test.status, test.code, test.field)
	}

	if _, err := pool.Exec(t.Context(), "ALTER TABLE meal_stock_debits ADD CONSTRAINT reject_test_debit CHECK (false)"); err != nil {
		t.Fatal(err)
	}
	expectStockError(t, request(handler, http.MethodPut, debitPath, "", debitBody), http.StatusInternalServerError, "storage_error", "")
	expectStockBalance(t, handler, lot.ID, 2000)
	expectStockBalance(t, other, otherLot.ID, 2000)
	expectMealStockDebit(t, request(handler, http.MethodGet, debitPath, "", ""), pending)
	if _, err := pool.Exec(t.Context(), "ALTER TABLE meal_stock_debits DROP CONSTRAINT reject_test_debit"); err != nil {
		t.Fatal(err)
	}

	completed := nutrition.StockDebitState{Status: "completed", Debit: &nutrition.StockDebit{LotID: lot.ID, QuantityMilli: 2000, QuantityUnit: "piece"}}
	expectMealStockDebit(t, request(handler, http.MethodPut, debitPath, "", debitBody), completed)
	expectStockBalance(t, handler, lot.ID, 0)
	expectMealStockDebit(t, request(handler, http.MethodPut, debitPath, "", completeDebitBody(lot.ID, 2000, "piece")), completed)
	expectMealStockDebit(t, request(handler, http.MethodGet, debitPath, "", ""), completed)
	expectStockError(t, request(handler, http.MethodPut, debitPath, "", completeDebitBody(lot.ID, 1000, "piece")),
		http.StatusConflict, "stock_debit_already_completed", "")

	after, err := store.Snapshot(t.Context(), owner)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("completing stock changed meal snapshot from %+v to %+v: %v", before, after, err)
	}
	expectStockMealWrites(t, pool, 1)
	var retainedReason string
	err = pool.QueryRow(t.Context(), `SELECT reason FROM meal_pending_stock_debits
		WHERE account_id = $1 AND meal_id = $2`, owner, meal.ID).Scan(&retainedReason)
	if err != nil || retainedReason != "lot_unknown" {
		t.Fatalf("deferred marker after completion = %q: %v", retainedReason, err)
	}

	deletePath := mealPath + "?revision=1"
	for range 2 {
		expectStatus(t, request(handler, http.MethodDelete, deletePath, "remove-deferred-meal", ""), http.StatusNoContent)
	}
	expectStockBalance(t, handler, lot.ID, 2000)
	expectStockError(t, request(handler, http.MethodGet, debitPath, "", ""), http.StatusNotFound, "meal_not_found", "")
	expectStockError(t, request(handler, http.MethodPut, debitPath, "", debitBody), http.StatusNotFound, "meal_not_found", "")
}

func TestReadStockDebitWithoutDeferredMarker(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	receipt := stockTestReceipt(t, handler, time.Now().Add(-time.Hour))
	lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	body := completeDebitBody(lot.ID, 1000, "piece")
	ordinary := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "ordinary-no-debit", create), http.StatusCreated)
	ordinaryPath := "/v1/meals/" + ordinary.ID + "/stock-debit"
	expectMealStockDebit(t, request(handler, http.MethodGet, ordinaryPath, "", ""), nutrition.StockDebitState{Status: "not_requested"})
	expectStockError(t, request(handler, http.MethodPut, ordinaryPath, "", body), http.StatusConflict, "stock_debit_not_pending", "")

	immediate := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "direct-debit", stockMealBody(lot.ID, 1000, "piece")), http.StatusCreated)
	directPath := "/v1/meals/" + immediate.ID + "/stock-debit"
	completed := nutrition.StockDebitState{Status: "completed", Debit: &nutrition.StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}}
	expectMealStockDebit(t, request(handler, http.MethodGet, directPath, "", ""), completed)
	expectStockError(t, request(handler, http.MethodPut, directPath, "", body), http.StatusConflict, "stock_debit_not_pending", "")
	expectStockBalance(t, handler, lot.ID, 1000)

	deferred := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "defer-then-delete", pendingMealBody("unit_unknown")), http.StatusCreated)
	mealPath := "/v1/meals/" + deferred.ID
	debitPath := mealPath + "/stock-debit"
	expectMealStockDebit(t, request(handler, http.MethodGet, debitPath, "", ""), nutrition.StockDebitState{Status: "pending", Reason: "unit_unknown"})
	expectStatus(t, request(handler, http.MethodDelete, mealPath+"?revision=1", "delete-before-debit", ""), http.StatusNoContent)
	expectStockError(t, request(handler, http.MethodGet, debitPath, "", ""), http.StatusNotFound, "meal_not_found", "")
	expectStockError(t, request(handler, http.MethodPut, debitPath, "", body), http.StatusNotFound, "meal_not_found", "")
	expectStockBalance(t, handler, lot.ID, 1000)
}

func TestConcurrentDeferredStockDebitCommands(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	receipt := stockTestReceipt(t, handler, time.Now().Add(-time.Hour))
	lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "defer-concurrent", pendingMealBody("lot_unknown")), http.StatusCreated)
	mealPath := "/v1/meals/" + meal.ID
	debitPath := mealPath + "/stock-debit"
	body := completeDebitBody(lot.ID, 2000, "piece")
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- request(handler, http.MethodPut, debitPath, "", body) }()
	}
	completed := nutrition.StockDebitState{Status: "completed", Debit: &nutrition.StockDebit{LotID: lot.ID, QuantityMilli: 2000, QuantityUnit: "piece"}}
	for range 2 {
		expectMealStockDebit(t, <-results, completed)
	}
	expectStockBalance(t, handler, lot.ID, 0)
	expectStockMealWrites(t, pool, 1)

	expectStatus(t, request(handler, http.MethodDelete, mealPath+"?revision=1", "remove-first-meal", ""), http.StatusNoContent)
	racing := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "defer-race-delete", pendingMealBody("lot_unknown")), http.StatusCreated)
	racingMealPath := "/v1/meals/" + racing.ID
	racingDebitPath := racingMealPath + "/stock-debit"
	go func() { results <- request(handler, http.MethodPut, racingDebitPath, "", body) }()
	deleted := request(handler, http.MethodDelete, racingMealPath+"?revision=1", "race-stock-delete", "")
	expectStatus(t, deleted, http.StatusNoContent)
	finished := <-results
	if finished.Code == http.StatusOK {
		expectMealStockDebit(t, finished, completed)
	} else {
		expectStockError(t, finished, http.StatusNotFound, "meal_not_found", "")
	}
	expectStockBalance(t, handler, lot.ID, 2000)
	expectStockError(t, request(handler, http.MethodGet, racingDebitPath, "", ""), http.StatusNotFound, "meal_not_found", "")
}
