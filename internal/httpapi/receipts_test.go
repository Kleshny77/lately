package httpapi

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"lately/internal/nutrition"
)

const receiptJSON = `{
	"fiscal_identity": {"fn": "0000000000001234", "fd": "052", "fp": "654321"},
	"purchased_at": "2026-11-24T00:21:02.123456789+03:00",
	"store_name": "Тестовый магазин",
	"items": [
		{"name": "Тестовый йогурт", "quantity_milli": 2000, "quantity_unit": "piece", "line_total_kopecks": 8699},
		{"name": "Тестовый образец", "quantity_milli": 1500, "quantity_unit": "g", "line_total_kopecks": 0}
	]
}`

func TestReceiptLifecycle(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "existing-meal", create), http.StatusCreated)
	before := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK)

	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			responses <- request(handler, http.MethodPost, "/v1/receipts", "", receiptJSON)
		}()
	}
	first, second := <-responses, <-responses
	if first.Code != http.StatusCreated {
		first, second = second, first
	}
	original := decode[nutrition.Receipt](t, first, http.StatusCreated)
	replayed := decode[nutrition.Receipt](t, second, http.StatusOK)
	path := "/v1/receipts/" + original.ID
	if original.ID == "" || first.Header().Get("Location") != path || second.Header().Get("Location") != path {
		t.Fatalf("receipt Location is missing: %v and %v", first.Header(), second.Header())
	}
	if !reflect.DeepEqual(original, replayed) || original.PurchasedAt.Format(time.RFC3339Nano) != "2026-11-23T21:21:02.123456Z" ||
		original.FiscalIdentity.FN != "0000000000001234" || original.StoreName != "Тестовый магазин" || len(original.Items) != 2 {
		t.Fatalf("unexpected receipt: %+v", original)
	}
	wantItems := []nutrition.SavedReceiptItem{
		{ReceiptItem: nutrition.ReceiptItem{Name: "Тестовый йогурт", QuantityMilli: 2000, QuantityUnit: "piece", LineTotalKopecks: new(int64(8699))}},
		{ReceiptItem: nutrition.ReceiptItem{Name: "Тестовый образец", QuantityMilli: 1500, QuantityUnit: "g", LineTotalKopecks: new(int64(0))}},
	}
	if !reflect.DeepEqual(original.Items, wantItems) {
		t.Fatalf("unexpected receipt items: %+v", original.Items)
	}
	var receipts, items int
	if err := pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM food_receipts),
		(SELECT count(*) FROM food_receipt_items)`).Scan(&receipts, &items); err != nil || receipts != 1 || items != 2 {
		t.Fatalf("concurrent repeat saved %d receipts and %d items: %v", receipts, items, err)
	}

	utc := strings.Replace(receiptJSON, "2026-11-24T00:21:02.123456789+03:00", "2026-11-23T21:21:02.123456Z", 1)
	normalized := decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", utc), http.StatusOK)
	if !reflect.DeepEqual(original, normalized) {
		t.Fatalf("equivalent UTC timestamp changed the receipt: %+v", normalized)
	}
	changed := strings.Replace(receiptJSON, `"line_total_kopecks": 0`, `"line_total_kopecks": null`, 1)
	conflict := decode[apiError](t, request(handler, http.MethodPost, "/v1/receipts", "", changed), http.StatusConflict)
	if conflict.Code != "receipt_payload_conflict" || conflict.ReceiptID != original.ID {
		t.Fatalf("unexpected conflict: %+v", conflict)
	}
	read := decode[nutrition.Receipt](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if !reflect.DeepEqual(original, read) {
		t.Fatalf("receipt changed after conflict: %+v", read)
	}

	otherIdentity := strings.Replace(receiptJSON, `"fd": "052"`, `"fd": "053"`, 1)
	different := decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", otherIdentity), http.StatusCreated)
	if different.ID == original.ID || !reflect.DeepEqual(different.Items, original.Items) {
		t.Fatalf("different receipt was not stored separately: %+v", different)
	}

	otherHandler := NewHandler(store, testSessions{account: "other-account"})
	notFound := decode[apiError](t, request(otherHandler, http.MethodGet, path, "", ""), http.StatusNotFound)
	if notFound.Code != "receipt_not_found" {
		t.Fatalf("unexpected response to foreign receipt read: %+v", notFound)
	}
	otherAccount := decode[nutrition.Receipt](t, request(otherHandler, http.MethodPost, "/v1/receipts", "", changed), http.StatusCreated)
	if otherAccount.ID == original.ID || otherAccount.Items[1].LineTotalKopecks != nil {
		t.Fatalf("unexpected other account receipt: %+v", otherAccount)
	}
	after := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("receipt changed the day's nutrition: before %+v, after %+v", before, after)
	}
}

func TestReceiptTransactionRollback(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	if _, err := pool.Exec(t.Context(), `ALTER TABLE food_receipt_items
		ADD CONSTRAINT reject_receipt_item CHECK (name <> 'Тестовый образец')`); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, request(handler, http.MethodPost, "/v1/receipts", "", receiptJSON), http.StatusInternalServerError)
	var receipts, items int
	if err := pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM food_receipts),
		(SELECT count(*) FROM food_receipt_items)`).Scan(&receipts, &items); err != nil || receipts != 0 || items != 0 {
		t.Fatalf("failed write left %d receipts and %d items: %v", receipts, items, err)
	}
	if _, err := pool.Exec(t.Context(), `ALTER TABLE food_receipt_items DROP CONSTRAINT reject_receipt_item`); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, request(handler, http.MethodPost, "/v1/receipts", "", receiptJSON), http.StatusCreated)
}

func TestReceiptAuthorizationAndValidation(t *testing.T) {
	handler := NewHandler(nil, testSessions{account: owner})
	expectStatus(t, requestWithToken(handler, "", http.MethodPost, "/v1/receipts", "", receiptJSON), http.StatusUnauthorized)
	expectStatus(t, requestWithToken(handler, "", http.MethodGet, "/v1/receipts/not-a-uuid", "", ""), http.StatusUnauthorized)
	expectStatus(t, request(handler, http.MethodGet, "/v1/receipts/not-a-uuid", "", ""), http.StatusNotFound)

	for _, test := range []struct{ field, old, new string }{
		{"fiscal_identity", "654321", "неизвестно"},
		{"purchased_at", "2026-11-24T00:21:02.123456789+03:00", "0001-01-01T00:00:00Z"},
		{"name", "Тестовый йогурт", "   "},
		{"quantity_milli", "2000", "0"},
		{"quantity_unit", "piece", "unknown"},
		{"line_total_kopecks", "8699", "-1"},
	} {
		t.Run(test.field, func(t *testing.T) {
			body := strings.Replace(receiptJSON, test.old, test.new, 1)
			result := decode[apiError](t, request(handler, http.MethodPost, "/v1/receipts", "", body), http.StatusBadRequest)
			if result.Code != "invalid_request" || result.Field != test.field {
				t.Fatalf("unexpected validation error: %+v", result)
			}
		})
	}
	empty := `{"fiscal_identity":{"fn":"1","fd":"2","fp":"3"},"purchased_at":"2026-11-24T00:21:02Z","items":[]}`
	invalidItems := decode[apiError](t, request(handler, http.MethodPost, "/v1/receipts", "", empty), http.StatusBadRequest)
	if invalidItems.Field != "items" {
		t.Fatalf("unexpected validation error: %+v", invalidItems)
	}
	expectStatus(t, request(handler, http.MethodPost, "/v1/receipts", "", receiptJSON+` {}`), http.StatusBadRequest)
}
