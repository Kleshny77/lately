package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"lately/internal/nutrition"
)

const lotsPath = "/v1/inventory/lots"

func stockReceiptBody(receiptID string, position int) string {
	return fmt.Sprintf(`{"receipt_id":%q,"item_position":%d}`, receiptID, position)
}

func stockMealBody(lotID string, quantity int64, unit string) string {
	return fmt.Sprintf(`{"name":"Тестовая порция","date":"2026-11-24","grams":180,"stock_debit":{"lot_id":%q,"quantity_milli":%d,"quantity_unit":%q}}`,
		lotID, quantity, unit)
}

func stockTestReceipt(t *testing.T, handler http.Handler, purchasedAt time.Time) nutrition.Receipt {
	t.Helper()
	body := strings.Replace(receiptJSON, "2026-11-24T00:21:02.123456789+03:00", purchasedAt.Format(time.RFC3339Nano), 1)
	return decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", body), http.StatusCreated)
}

func expectStockError(t *testing.T, response *httptest.ResponseRecorder, status int, code, field string) {
	t.Helper()
	if got := decode[apiError](t, response, status); got != (apiError{Code: code, Field: field}) {
		t.Fatalf("got %+v, want %s %s", got, code, field)
	}
}

func expectStockBalance(t *testing.T, handler http.Handler, lotID string, want int64) {
	t.Helper()
	lot := decode[nutrition.StockLot](t, request(handler, http.MethodGet, lotsPath+"/"+lotID, "", ""), http.StatusOK)
	if lot.RemainingQuantityMilli != want {
		t.Fatalf("remaining quantity = %d, want %d", lot.RemainingQuantityMilli, want)
	}
}

func expectStockMealWrites(t *testing.T, pool *pgxpool.Pool, want int) {
	t.Helper()
	var meals, revisions, debits, operations, changes, cursor int
	err := pool.QueryRow(t.Context(), `SELECT
		(SELECT count(*) FROM meals WHERE account_id = $1),
		(SELECT count(*) FROM meal_revisions WHERE account_id = $1),
		(SELECT count(*) FROM meal_stock_debits WHERE account_id = $1),
		(SELECT count(*) FROM meal_operations WHERE account_id = $1),
		(SELECT count(*) FROM meal_changes WHERE account_id = $1),
		(SELECT sync_cursor FROM accounts WHERE id = $1)`, owner).
		Scan(&meals, &revisions, &debits, &operations, &changes, &cursor)
	if err != nil || meals != want || revisions != want || debits != want || operations != want || changes != want || cursor != want {
		t.Fatalf("want %d writes each: meals=%d revisions=%d debits=%d operations=%d changes=%d cursor=%d: %v",
			want, meals, revisions, debits, operations, changes, cursor, err)
	}
}

func TestStockLotConfirmation(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	past := time.Now().Add(-time.Hour)
	receipt := stockTestReceipt(t, handler, past)
	otherReceipt := stockTestReceipt(t, other, past)
	body := stockReceiptBody(receipt.ID, 1)
	var count int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM inventory_lots").Scan(&count); err != nil || count != 0 {
		t.Fatalf("receipt created a lot: count=%d, error=%v", count, err)
	}

	expectStockError(t, requestWithToken(handler, "", http.MethodPost, lotsPath, "", body), http.StatusUnauthorized, "unauthorized", "")
	expectStockError(t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody("invalid", 1)), http.StatusBadRequest, "invalid_request", "receipt_id")
	expectStockError(t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 0)), http.StatusBadRequest, "invalid_request", "item_position")
	expectStockError(t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 3)), http.StatusNotFound, "receipt_item_not_found", "")
	expectStockError(t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(otherReceipt.ID, 1)), http.StatusNotFound, "receipt_item_not_found", "")
	futureBody := strings.ReplaceAll(receiptJSON, "0000000000001234", "0000000000002345")
	futureBody = strings.Replace(futureBody, "2026-11-24T00:21:02.123456789+03:00", time.Now().Add(time.Hour).Format(time.RFC3339Nano), 1)
	futureReceipt := decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", futureBody), http.StatusCreated)
	expectStockError(t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(futureReceipt.ID, 1)), http.StatusConflict, "receipt_in_future", "")

	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { responses <- request(handler, http.MethodPost, lotsPath, "", body) }()
	}
	first, second := <-responses, <-responses
	if first.Code != http.StatusCreated {
		first, second = second, first
	}
	lot := decode[nutrition.StockLot](t, first, http.StatusCreated)
	replayed := decode[nutrition.StockLot](t, second, http.StatusOK)
	path := lotsPath + "/" + lot.ID
	if lot.ID == "" || lot.ReceiptID != receipt.ID || lot.ItemPosition != 1 || lot.ReceivedQuantityMilli != 2000 ||
		lot.RemainingQuantityMilli != 2000 || lot.QuantityUnit != "piece" || lot.ReceivedAt.IsZero() ||
		lot != replayed || first.Header().Get("Location") != path || second.Header().Get("Location") != path {
		t.Fatalf("lots differ or lost the position quantity: %+v and %+v", lot, replayed)
	}
	if got := decode[nutrition.StockLot](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK); got != lot {
		t.Fatalf("read lot = %+v, want %+v", got, lot)
	}
	expectStockError(t, request(other, http.MethodGet, path, "", ""), http.StatusNotFound, "stock_lot_not_found", "")
	expectStockError(t, request(handler, http.MethodGet, lotsPath+"/invalid", "", ""), http.StatusNotFound, "stock_lot_not_found", "")
	expectStockError(t, requestWithToken(handler, "", http.MethodGet, path, "", ""), http.StatusUnauthorized, "unauthorized", "")
	expectStockMealWrites(t, pool, 0)
}

func TestConfirmedStockDebitThroughMealLifecycle(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	past := time.Now().Add(-time.Hour)
	identity := &nutrition.ProductIdentity{GTIN: "4006381333931"}
	acquired, err := store.CreateProductCard(t.Context(), owner, nutrition.CreateProduct{Name: "Тестовый йогурт", Identity: identity})
	if err != nil {
		t.Fatal(err)
	}
	receipt, _, err := store.CreateReceipt(t.Context(), owner, nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "1", FD: "2", FP: "3"},
		PurchasedAt:    past,
		Items:          []nutrition.ReceiptItem{{Name: acquired.Name, QuantityMilli: 1000, QuantityUnit: "piece", Identity: identity}},
	})
	if err != nil || len(receipt.Items) != 1 || receipt.Items[0].ProductID == nil || *receipt.Items[0].ProductID != acquired.ID {
		t.Fatalf("receipt is not linked to the acquired product: %+v, %v", receipt, err)
	}
	body := stockReceiptBody(receipt.ID, 1)
	lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", body), http.StatusCreated)
	otherReceipt := stockTestReceipt(t, other, past)
	otherLot := decode[nutrition.StockLot](t, request(other, http.MethodPost, lotsPath, "", stockReceiptBody(otherReceipt.ID, 1)), http.StatusCreated)

	for _, test := range []struct {
		lotID    string
		quantity int64
		unit     string
		status   int
		code     string
		field    string
	}{
		{"bad-uuid", 1000, "piece", http.StatusBadRequest, "invalid_request", "stock_debit.lot_id"},
		{lot.ID, 0, "piece", http.StatusBadRequest, "invalid_request", "stock_debit.quantity_milli"},
		{lot.ID, 1000, "kg", http.StatusBadRequest, "invalid_request", "stock_debit.quantity_unit"},
		{lot.ID, 1000, "g", http.StatusConflict, "stock_unit_mismatch", ""},
		{lot.ID, 1001, "piece", http.StatusConflict, "insufficient_stock", ""},
		{otherLot.ID, 1000, "piece", http.StatusNotFound, "stock_lot_not_found", ""},
		{"ac287016-4f2b-4b15-8b44-80394af36c33", 1000, "piece", http.StatusNotFound, "stock_lot_not_found", ""},
	} {
		response := request(handler, http.MethodPost, "/v1/meals", "record-debit", stockMealBody(test.lotID, test.quantity, test.unit))
		expectStockError(t, response, test.status, test.code, test.field)
	}
	expectStockBalance(t, handler, lot.ID, 1000)
	expectStockBalance(t, other, otherLot.ID, 2000)
	expectStockMealWrites(t, pool, 0)

	product, err := store.CreateProduct(t.Context(), owner, "Тестовый аналог йогурта")
	if err != nil {
		t.Fatal(err)
	}
	version, err := store.RecordProductComposition(t.Context(), owner, product.ID, nutrition.ProductCompositionInput{
		SourceURL: "https://example.test/yogurt-analog",
		Nutrients: []nutrition.ProductNutrientInput{{
			NutrientCode: "protein", AmountMilli: new(int64(12000)), Unit: "g", BasisUnit: "g", BasisMilli: 100_000,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mealBody := strings.TrimSuffix(stockMealBody(strings.ToUpper(lot.ID), 1000, "piece"), "}") +
		fmt.Sprintf(`,"composition_version_id":%q}`, version.ID)
	created := request(handler, http.MethodPost, "/v1/meals", "record-debit", mealBody)
	meal := decode[nutrition.Meal](t, created, http.StatusCreated)
	if meal.Grams != 180 || meal.ProteinMg == nil || *meal.ProteinMg != 21600 || meal.CompositionVersionID == nil ||
		*meal.CompositionVersionID != version.ID {
		t.Fatalf("lot changed the meal's portion or composition: %+v", meal)
	}

	replay := request(handler, http.MethodPost, "/v1/meals", "record-debit",
		strings.Replace(mealBody, strings.ToUpper(lot.ID), lot.ID, 1))
	expectStatus(t, replay, http.StatusCreated)
	if created.Body.String() != replay.Body.String() || created.Header().Get("Location") != replay.Header().Get("Location") {
		t.Fatal("the idempotent response changed after depletion")
	}
	expectStockError(t, request(handler, http.MethodPost, "/v1/meals", "record-debit",
		strings.Replace(mealBody, `"quantity_milli":1000`, `"quantity_milli":500`, 1)),
		http.StatusConflict, "operation_id_reused", "")
	expectStockMealWrites(t, pool, 1)
	if got := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", body), http.StatusOK); got.ID != lot.ID ||
		got.ReceivedQuantityMilli != 1000 || got.RemainingQuantityMilli != 0 {
		t.Fatalf("reconfirming the receipt reset the lot: %+v", got)
	}

	mealPath := "/v1/meals/" + meal.ID
	corrected := decode[nutrition.Meal](t, request(handler, http.MethodPatch, mealPath+"/portion", "correct-debited-meal",
		`{"revision":1,"grams":90}`), http.StatusOK)
	if corrected.Grams != 90 || corrected.ProteinMg == nil || *corrected.ProteinMg != 10800 {
		t.Fatalf("portion was not corrected: %+v", corrected)
	}
	expectStockBalance(t, handler, lot.ID, 0)
	stale := decode[apiError](t, request(handler, http.MethodDelete, mealPath+"?revision=1", "stale-delete", ""), http.StatusConflict)
	if stale.Code != "revision_conflict" || stale.Current == nil || stale.Current.Revision != 2 {
		t.Fatalf("unexpected stale delete response: %+v", stale)
	}
	expectStockBalance(t, handler, lot.ID, 0)

	deletePath := mealPath + "?revision=2"
	expectStatus(t, request(handler, http.MethodDelete, deletePath, "delete-debited-meal", ""), http.StatusNoContent)
	expectStockBalance(t, handler, lot.ID, 1000)
	expectStatus(t, request(handler, http.MethodDelete, deletePath, "delete-debited-meal", ""), http.StatusNoContent)
	expectStockError(t, request(handler, http.MethodDelete, deletePath, "delete-again", ""), http.StatusNotFound, "meal_not_found", "")
	expectStockBalance(t, handler, lot.ID, 1000)

	var restoredAt *time.Time
	var historicalLotID string
	var quantity int64
	err = pool.QueryRow(t.Context(), `SELECT lot_id::text, quantity_milli, restored_at FROM meal_stock_debits
		WHERE account_id = $1 AND meal_id = $2`, owner, meal.ID).Scan(&historicalLotID, &quantity, &restoredAt)
	if err != nil || historicalLotID != lot.ID || quantity != 1000 || restoredAt == nil {
		t.Fatalf("restored debit lost its history: lot=%s amount=%d restored=%v err=%v", historicalLotID, quantity, restoredAt, err)
	}
}

func TestConcurrentStockDebitsCannotOverspend(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	receipt := stockTestReceipt(t, handler, time.Now().Add(-time.Hour))
	lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 2)), http.StatusCreated)
	body := stockMealBody(lot.ID, 1000, "g")
	responses := make(chan *httptest.ResponseRecorder, 2)
	for i := range 2 {
		go func() {
			responses <- request(handler, http.MethodPost, "/v1/meals", fmt.Sprintf("concurrent-debit-%d", i), body)
		}()
	}
	first, second := <-responses, <-responses
	if first.Code != http.StatusCreated {
		first, second = second, first
	}
	expectStatus(t, first, http.StatusCreated)
	expectStockError(t, second, http.StatusConflict, "insufficient_stock", "")
	expectStockBalance(t, handler, lot.ID, 500)
	expectStockMealWrites(t, pool, 1)
}

func TestStockDebitRollsBackWhenSyncFails(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	receipt := stockTestReceipt(t, handler, time.Now().Add(-time.Hour))
	lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	before, err := store.Snapshot(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Exec(t.Context(), "ALTER TABLE meal_changes ADD CONSTRAINT reject_test_sync CHECK (false)"); err != nil {
		t.Fatal(err)
	}
	body := stockMealBody(lot.ID, 1000, "piece")
	expectStockError(t, request(handler, http.MethodPost, "/v1/meals", "retry-after-sync-failure", body),
		http.StatusInternalServerError, "storage_error", "")
	expectStockBalance(t, handler, lot.ID, 2000)
	expectStockMealWrites(t, pool, 0)
	after, err := store.Snapshot(t.Context(), owner)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("failed debit changed the snapshot from %+v to %+v: %v", before, after, err)
	}
	if _, err := pool.Exec(t.Context(), "ALTER TABLE meal_changes DROP CONSTRAINT reject_test_sync"); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, request(handler, http.MethodPost, "/v1/meals", "retry-after-sync-failure", body), http.StatusCreated)
	expectStockBalance(t, handler, lot.ID, 1000)
	expectStockMealWrites(t, pool, 1)
}
