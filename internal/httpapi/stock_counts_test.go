package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func stockCountBody(name string, quantity int64, unit string, countedAt time.Time) string {
	return fmt.Sprintf(`{"name":%q,"quantity_milli":%d,"quantity_unit":%q,"counted_at":%q}`,
		name, quantity, unit, countedAt.Format(time.RFC3339Nano))
}

func latestStockCountPath(name, unit string) string {
	return stockCountsPath + "?" + url.Values{"name": {name}, "quantity_unit": {unit}}.Encode()
}

func expectStockCount(t *testing.T, response *httptest.ResponseRecorder, status int, want nutrition.StockCount) {
	t.Helper()
	if got := decode[nutrition.StockCount](t, response, status); got != want {
		t.Fatalf("stock count = %+v, want %+v", got, want)
	}
}

func TestStockCountHistoryAndGroups(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	observed := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Second).Add(123456789 * time.Nanosecond)
	body := stockCountBody("  Яйца  куриные  ", 3000, "piece", observed.In(time.FixedZone("UTC+3", 3*3600)))
	created := request(handler, http.MethodPost, stockCountsPath, "", body)
	first := decode[nutrition.StockCount](t, created, http.StatusCreated)
	path := stockCountsPath + "/" + first.ID
	if first.ID == "" || first.Name != "Яйца  куриные" || first.QuantityMilli != 3000 || first.QuantityUnit != "piece" ||
		first.CountedAt != observed.Truncate(time.Microsecond) || created.Header().Get("Location") != path {
		t.Fatalf("unexpected first count: %+v, Location=%s", first, created.Header().Get("Location"))
	}
	for _, sameObservation := range []time.Time{observed, observed.Add(-222 * time.Nanosecond)} {
		replayed := request(handler, http.MethodPost, stockCountsPath, "", stockCountBody("яЙЦА\tКУРИНЫЕ", 3000, "piece", sameObservation))
		expectStockCount(t, replayed, http.StatusOK, first)
		if replayed.Header().Get("Location") != path {
			t.Fatalf("replay Location = %s, want %s", replayed.Header().Get("Location"), path)
		}
	}
	expectStockError(t, request(handler, http.MethodPost, stockCountsPath, "", stockCountBody("ЯЙЦА куриные", 1000, "piece", observed)),
		http.StatusConflict, "stock_count_conflict", "")
	group := latestStockCountPath("яЙЦА\u00a0КУРИНЫЕ", "piece")
	expectStockCount(t, request(handler, http.MethodGet, group, "", ""), http.StatusOK, first)

	newest := decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "",
		stockCountBody("Яйца куриные", 4000, "piece", observed.Add(time.Hour))), http.StatusCreated)
	oldest := decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "",
		stockCountBody("яйца куриные", 2000, "piece", observed.Add(-time.Hour))), http.StatusCreated)
	if newest.ID == first.ID || oldest.ID == first.ID || oldest.ID == newest.ID {
		t.Fatalf("separate moments share IDs: %s, %s, %s", oldest.ID, first.ID, newest.ID)
	}
	expectStockCount(t, request(handler, http.MethodGet, group, "", ""), http.StatusOK, newest)
	expectStockCount(t, request(handler, http.MethodGet, stockCountsPath+"/"+strings.ToUpper(oldest.ID), "", ""), http.StatusOK, oldest)
	expectStockCount(t, request(handler, http.MethodGet, path, "", ""), http.StatusOK, first)

	zero := decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "",
		stockCountBody("Яйца куриные", 0, "g", observed.Add(time.Hour))), http.StatusCreated)
	if zero.ID == newest.ID || zero.QuantityMilli != 0 {
		t.Fatalf("another unit or zero amount was lost: %+v", zero)
	}
	expectStockCount(t, request(handler, http.MethodGet, latestStockCountPath("ЯЙЦА КУРИНЫЕ", "g"), "", ""), http.StatusOK, zero)
	expectStockCount(t, request(handler, http.MethodGet, group, "", ""), http.StatusOK, newest)
	expectStockError(t, request(handler, http.MethodGet, latestStockCountPath("Яйцо куриное", "piece"), "", ""),
		http.StatusNotFound, "stock_count_not_found", "")

	greek := decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "",
		stockCountBody("ΟΣ", 1000, "piece", observed)), http.StatusCreated)
	expectStockCount(t, request(handler, http.MethodGet, latestStockCountPath("ος", "piece"), "", ""), http.StatusOK, greek)
	expectStockCount(t, request(handler, http.MethodPost, stockCountsPath, "", stockCountBody("οσ", 1000, "piece", observed)), http.StatusOK, greek)
	decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "", stockCountBody("Maße", 1000, "piece", observed)), http.StatusCreated)
	expectStockError(t, request(handler, http.MethodGet, latestStockCountPath("Masse", "piece"), "", ""),
		http.StatusNotFound, "stock_count_not_found", "")

	expectStockError(t, request(other, http.MethodGet, path, "", ""), http.StatusNotFound, "stock_count_not_found", "")
	expectStockError(t, request(other, http.MethodGet, group, "", ""), http.StatusNotFound, "stock_count_not_found", "")
	otherCount := decode[nutrition.StockCount](t, request(other, http.MethodPost, stockCountsPath, "", body), http.StatusCreated)
	if otherCount.ID == first.ID {
		t.Fatal("observation key was shared between accounts")
	}
	expectStockCount(t, request(other, http.MethodGet, group, "", ""), http.StatusOK, otherCount)
	expectStockCount(t, request(handler, http.MethodGet, group, "", ""), http.StatusOK, newest)

	var receipts, products, lots int
	err := pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM food_receipts),
		(SELECT count(*) FROM food_products), (SELECT count(*) FROM inventory_lots)`).Scan(&receipts, &products, &lots)
	if err != nil || receipts != 0 || products != 0 || lots != 0 {
		t.Fatalf("counts implicitly created receipts=%d products=%d lots=%d: %v", receipts, products, lots, err)
	}
}

func TestStockCountValidationAndIsolation(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	observed := time.Now().Add(-time.Hour)
	validBody := stockCountBody("Яйца", 3000, "piece", observed)
	for _, attempt := range []struct {
		method, target, body string
	}{
		{http.MethodPost, stockCountsPath, validBody},
		{http.MethodGet, latestStockCountPath("Яйца", "piece"), ""},
		{http.MethodGet, stockCountsPath + "/ac287016-4f2b-4b15-8b44-80394af36c33", ""},
	} {
		expectStockError(t, requestWithToken(handler, "", attempt.method, attempt.target, "", attempt.body),
			http.StatusUnauthorized, "unauthorized", "")
	}
	for _, test := range []struct {
		body  string
		field string
	}{
		{strings.Replace(validBody, `"quantity_milli":3000,`, "", 1), "quantity_milli"},
		{strings.Replace(validBody, `"quantity_milli":3000`, `"quantity_milli":null`, 1), "quantity_milli"},
		{stockCountBody("Яйца", -1, "piece", observed), "quantity_milli"},
		{stockCountBody("Яйца", 3000, "kg", observed), "quantity_unit"},
		{stockCountBody("Яйца", 3000, "piece", time.Now().Add(time.Hour)), "counted_at"},
		{stockCountBody("Яйца", 3000, "piece", time.Time{}), "counted_at"},
		{stockCountBody(" ", 3000, "piece", observed), "name"},
	} {
		expectStockError(t, request(handler, http.MethodPost, stockCountsPath, "", test.body),
			http.StatusBadRequest, "invalid_request", test.field)
	}
	for _, test := range []struct {
		query string
		field string
	}{
		{"?name=%XY&quantity_unit=piece", "query"},
		{"?quantity_unit=piece", "name"},
		{"?name=x", "quantity_unit"},
		{"?name=x&name=y&quantity_unit=piece", "name"},
		{"?name=x&quantity_unit=piece&quantity_unit=g", "quantity_unit"},
		{"?name=x&quantity_unit=kg", "quantity_unit"},
	} {
		expectStockError(t, request(handler, http.MethodGet, stockCountsPath+test.query, "", ""),
			http.StatusBadRequest, "invalid_request", test.field)
	}
	expectStockError(t, request(handler, http.MethodGet, stockCountsPath+"/bad-id", "", ""),
		http.StatusNotFound, "stock_count_not_found", "")

	receipt := stockTestReceipt(t, handler, observed)
	lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "meal-before-count", stockMealBody(lot.ID, 1000, "piece")), http.StatusCreated)
	before, err := store.Snapshot(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	group := latestStockCountPath(receipt.Items[0].Name, lot.QuantityUnit)
	expectStockError(t, request(handler, http.MethodGet, group, "", ""), http.StatusNotFound, "stock_count_not_found", "")
	decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "",
		stockCountBody(receipt.Items[0].Name, 0, lot.QuantityUnit, observed)), http.StatusCreated)
	expectStockBalance(t, handler, lot.ID, 1000)
	after, err := store.Snapshot(t.Context(), owner)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("stock count changed the meal snapshot from %+v to %+v: %v", before, after, err)
	}
	saved := decode[nutrition.Receipt](t, request(handler, http.MethodGet, "/v1/receipts/"+receipt.ID, "", ""), http.StatusOK)
	if !reflect.DeepEqual(saved, receipt) {
		t.Fatalf("stock count changed the receipt from %+v to %+v", receipt, saved)
	}
	expectStockMealWrites(t, pool, 1)
	var counts int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM inventory_counts").Scan(&counts); err != nil || counts != 1 {
		t.Fatalf("want one valid observation, got %d: %v", counts, err)
	}
}

func TestConcurrentStockCountRecordsFirstObservation(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	observed := time.Now().Add(-time.Hour)
	for _, test := range []struct {
		secondQuantity int64
		repeatStatus   int
		moment         time.Time
	}{
		{3000, http.StatusOK, observed},
		{2000, http.StatusConflict, observed.Add(-time.Minute)},
	} {
		responses := make(chan *httptest.ResponseRecorder, 2)
		for _, body := range []string{
			stockCountBody("Яйца", 3000, "piece", test.moment),
			stockCountBody(" ЯЙЦА ", test.secondQuantity, "piece", test.moment),
		} {
			go func() { responses <- request(handler, http.MethodPost, stockCountsPath, "", body) }()
		}
		first, second := <-responses, <-responses
		if first.Code != http.StatusCreated {
			first, second = second, first
		}
		winner := decode[nutrition.StockCount](t, first, http.StatusCreated)
		if test.repeatStatus == http.StatusOK {
			expectStockCount(t, second, test.repeatStatus, winner)
		} else {
			expectStockError(t, second, test.repeatStatus, "stock_count_conflict", "")
		}
		expectStockCount(t, request(handler, http.MethodGet, stockCountsPath+"/"+winner.ID, "", ""), http.StatusOK, winner)
	}
	var count int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM inventory_counts").Scan(&count); err != nil || count != 2 {
		t.Fatalf("want one row per observation moment, got %d: %v", count, err)
	}
}
