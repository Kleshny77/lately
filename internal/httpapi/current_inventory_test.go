package httpapi

import (
	"encoding/json"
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

func currentInventoryPath(name, unit string) string {
	return "/v1/inventory/current?" + url.Values{"name": {name}, "quantity_unit": {unit}}.Encode()
}

func stockAdjustmentBody(quantity int64, unit string) string {
	return fmt.Sprintf(`{"quantity_milli":%d,"quantity_unit":%q}`, quantity, unit)
}

func expectCurrentInventory(t *testing.T, response *httptest.ResponseRecorder, status string, min, max, recipe *int64, count *nutrition.StockCount) {
	t.Helper()
	got := decode[nutrition.CurrentInventory](t, response, http.StatusOK)
	if got.Name == "" || got.QuantityUnit != "piece" || got.Status != status || !reflect.DeepEqual(got.MinQuantityMilli, min) ||
		!reflect.DeepEqual(got.MaxQuantityMilli, max) || !reflect.DeepEqual(got.RecipeAvailableMilli, recipe) || !reflect.DeepEqual(got.LastCount, count) {
		t.Fatalf("unexpected inventory for status %q: %s", status, response.Body.String())
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	for key, shouldAppear := range map[string]bool{
		"min_quantity_milli": min != nil, "max_quantity_milli": max != nil, "recipe_available_milli": recipe != nil, "last_count": count != nil,
	} {
		if _, appeared := fields[key]; appeared != shouldAppear {
			t.Fatalf("presence of %s is %v in %s", key, appeared, response.Body.String())
		}
	}
}

func TestCurrentInventoryShowsPhysicalCountAndConservativeBalance(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	receipt := stockTestReceipt(t, handler, time.Now().Add(-time.Hour))
	path := currentInventoryPath(" тестовый  ЙОГУРТ ", "piece")
	unknown := request(handler, http.MethodGet, path, "", "")
	expectCurrentInventory(t, unknown, "unknown", nil, nil, nil, nil)
	if got := unknown.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	expectStockError(t, requestWithToken(handler, "", http.MethodGet, path, "", ""), http.StatusUnauthorized, "unauthorized", "")
	for _, test := range []struct{ query, field string }{
		{"name=%GG&quantity_unit=piece", "query"},
		{"name=one&name=two&quantity_unit=piece", "name"},
		{"name=one&quantity_unit=piece&quantity_unit=g", "quantity_unit"},
		{"name=one", "quantity_unit"},
		{"name=one&quantity_unit=kg", "quantity_unit"},
	} {
		expectStockError(t, request(handler, http.MethodGet, "/v1/inventory/current?"+test.query, "", ""),
			http.StatusBadRequest, "invalid_request", test.field)
	}

	lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	expectCurrentInventory(t, request(handler, http.MethodGet, path, "", ""), "calculated", new(int64(2000)), new(int64(2000)), new(int64(2000)), nil)
	count := decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "",
		stockCountBody(receipt.Items[0].Name, 3000, "piece", lot.ReceivedAt)), http.StatusCreated)
	expectCurrentInventory(t, request(handler, http.MethodGet, path, "", ""), "confirmed", new(int64(3000)), new(int64(3000)), new(int64(3000)), &count)
	expectCurrentInventory(t, request(other, http.MethodGet, path, "", ""), "unknown", nil, nil, nil, nil)
	adjustmentPath := lotsPath + "/" + lot.ID + "/adjustments"
	decode[nutrition.StockLotAdjustment](t, request(handler, http.MethodPost, adjustmentPath, "half-package", stockAdjustmentBody(500, "piece")), http.StatusCreated)
	expectCurrentInventory(t, request(handler, http.MethodGet, path, "", ""), "calculated", new(int64(2500)), new(int64(2500)), new(int64(2500)), &count)
	meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "half-package", stockMealBody(lot.ID, 500, "piece")), http.StatusCreated)
	expectCurrentInventory(t, request(handler, http.MethodGet, path, "", ""), "calculated", new(int64(2000)), new(int64(2500)), new(int64(2000)), &count)
	expectStatus(t, request(handler, http.MethodDelete, "/v1/meals/"+meal.ID+"?revision=1", "remove-meal", ""), http.StatusNoContent)
	expectCurrentInventory(t, request(handler, http.MethodGet, path, "", ""), "calculated", new(int64(2500)), new(int64(2500)), new(int64(2500)), &count)

	emptyCount := decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "",
		stockCountBody("Яйца", 0, "piece", lot.ReceivedAt)), http.StatusCreated)
	expectCurrentInventory(t, request(handler, http.MethodGet, currentInventoryPath("Яйца", "piece"), "", ""), "empty", new(int64(0)), new(int64(0)), nil, &emptyCount)
}

func TestStockLotAdjustmentHTTPAuthorizationAndStableReplay(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	receipt := stockTestReceipt(t, handler, time.Now().Add(-time.Hour))
	lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	otherLot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 2)), http.StatusCreated)
	path := lotsPath + "/" + lot.ID + "/adjustments"
	half := stockAdjustmentBody(500, "piece")
	expectStockError(t, requestWithToken(handler, "", http.MethodPost, path, "adjust", half), http.StatusUnauthorized, "unauthorized", "")
	expectStockError(t, request(other, http.MethodPost, path, "adjust", half), http.StatusNotFound, "stock_lot_not_found", "")
	for _, test := range []struct {
		lotID, key, body string
		status           int
		code, field      string
	}{
		{"bad-uuid", "adjust", half, http.StatusNotFound, "stock_lot_not_found", ""},
		{lot.ID, "", half, http.StatusBadRequest, "invalid_request", "Idempotency-Key"},
		{lot.ID, "bad key", half, http.StatusBadRequest, "invalid_request", "Idempotency-Key"},
		{lot.ID, "adjust", `{"date":"today"}`, http.StatusBadRequest, "invalid_request", "body"},
		{lot.ID, "adjust", stockAdjustmentBody(0, "piece"), http.StatusBadRequest, "invalid_request", "quantity_milli"},
		{lot.ID, "adjust", stockAdjustmentBody(500, "kg"), http.StatusBadRequest, "invalid_request", "quantity_unit"},
		{lot.ID, "adjust", stockAdjustmentBody(500, "g"), http.StatusConflict, "stock_unit_mismatch", ""},
		{lot.ID, "adjust", stockAdjustmentBody(2001, "piece"), http.StatusConflict, "insufficient_stock", ""},
	} {
		expectStockError(t, request(handler, http.MethodPost, lotsPath+"/"+test.lotID+"/adjustments", test.key, test.body),
			test.status, test.code, test.field)
	}
	first := decode[nutrition.StockLotAdjustment](t, request(handler, http.MethodPost, path, "adjust", half), http.StatusCreated)
	if first.LotID != lot.ID || first.QuantityMilli != 500 || first.QuantityUnit != "piece" || first.AdjustedAt.IsZero() || first.RemainingQuantityMilli != 1500 {
		t.Fatalf("unexpected first adjustment: %+v", first)
	}
	decode[nutrition.StockLotAdjustment](t, request(handler, http.MethodPost, path, "finish", stockAdjustmentBody(1500, "piece")), http.StatusCreated)
	uppercasePath := lotsPath + "/" + strings.ToUpper(lot.ID) + "/adjustments"
	replayed := decode[nutrition.StockLotAdjustment](t, request(handler, http.MethodPost, uppercasePath, "adjust", half), http.StatusOK)
	if replayed != first {
		t.Fatalf("replay after depletion changed the saved response: %+v, want %+v", replayed, first)
	}
	expectStockError(t, request(handler, http.MethodPost, path, "adjust", stockAdjustmentBody(400, "piece")),
		http.StatusConflict, "operation_id_reused", "")
	expectStockError(t, request(handler, http.MethodPost, lotsPath+"/"+otherLot.ID+"/adjustments", "adjust", stockAdjustmentBody(500, "g")),
		http.StatusConflict, "operation_id_reused", "")
	expectCurrentInventory(t, request(handler, http.MethodGet, currentInventoryPath(receipt.Items[0].Name, "piece"), "", ""),
		"empty", new(int64(0)), new(int64(0)), nil, nil)
	expectStockBalance(t, handler, lot.ID, 0)
	expectStockBalance(t, handler, otherLot.ID, 1500)
	expectStockMealWrites(t, pool, 0)
}
