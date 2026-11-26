package httpapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func TestManualPurchaseHTTPLotAndSearch(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	const purchasePath = "/v1/inventory/lots/manual"
	const productName = "Йогурт тестовый 130 г"
	const operation = "purchase-without-receipt"
	purchasedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	input := nutrition.CreateManualStockLot{
		PurchasedAt: purchasedAt, QuantityUnit: "piece", QuantityMilli: 2_000,
		Product: &nutrition.CreateProduct{Name: productName, Identity: &nutrition.ProductIdentity{
			GTIN: "4006381333931",
			Variant: &nutrition.ProductVariant{
				Brand: "Тестовый бренд", Name: "Йогурт натуральный", PackageQuantityMilli: 130_000, PackageUnit: "g",
			},
		}},
	}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	requestBody := string(body)
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodPost, purchasePath, operation, requestBody))
	expectStockError(t, request(handler, http.MethodPost, purchasePath, "", requestBody), http.StatusBadRequest, "invalid_request", "Idempotency-Key")

	created := request(handler, http.MethodPost, purchasePath, operation, requestBody)
	lot := decode[nutrition.StockLot](t, created, http.StatusCreated)
	lotPath := "/v1/inventory/lots/" + lot.ID
	if lot.ID == "" || created.Header().Get("Location") != lotPath || lot.ManualPurchase == nil ||
		lot.ManualPurchase.Name != productName || !lot.ManualPurchase.PurchasedAt.Equal(purchasedAt) ||
		lot.ReceivedQuantityMilli != 2_000 || lot.RemainingQuantityMilli != 2_000 || lot.QuantityUnit != "piece" {
		t.Fatalf("unexpected purchase: %s", created.Body)
	}
	if strings.Contains(created.Body.String(), `"receipt_id"`) || strings.Contains(created.Body.String(), `"item_position"`) {
		t.Fatalf("manual lot exposed receipt fields: %s", created.Body)
	}
	expectStockError(t, request(other, http.MethodGet, lotPath, "", ""), http.StatusNotFound, "stock_lot_not_found", "")
	if stored := decode[nutrition.StockLot](t, request(handler, http.MethodGet, lotPath, "", ""), http.StatusOK); !reflect.DeepEqual(stored, lot) {
		t.Fatalf("read lot = %+v, want %+v", stored, lot)
	}

	searchPath := "/v1/products/" + lot.ManualPurchase.ProductID + "/nutrient-search"
	job := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, searchPath, "", ""), http.StatusOK)
	if job.ID == "" || job.Status != "queued" || job.ProductID != lot.ManualPurchase.ProductID {
		t.Fatalf("purchase search = %+v", job)
	}
	adjustment := request(handler, http.MethodPost, lotPath+"/adjustments", "test-physical-use", `{"quantity_milli":1000,"quantity_unit":"piece"}`)
	decode[nutrition.StockLotAdjustment](t, adjustment, http.StatusCreated)
	replay := request(handler, http.MethodPost, purchasePath, operation, requestBody)
	replayed := decode[nutrition.StockLot](t, replay, http.StatusOK)
	if replayed.ID != lot.ID || replayed.RemainingQuantityMilli != 1_000 || replay.Header().Get("Location") != lotPath {
		t.Fatalf("purchase retry did not preserve depletion: %s", replay.Body)
	}
	expectStockError(t, request(handler, http.MethodPost, purchasePath, operation, strings.Replace(requestBody, `"quantity_milli":2000`, `"quantity_milli":3000`, 1)),
		http.StatusConflict, "operation_id_reused", "")

	newLot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, purchasePath, "another-purchase", requestBody), http.StatusCreated)
	if newLot.ID == lot.ID || newLot.ManualPurchase == nil || newLot.ManualPurchase.ProductID != lot.ManualPurchase.ProductID {
		t.Fatalf("second purchase = %+v", newLot)
	}
	if search := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, searchPath, "", ""), http.StatusOK); !reflect.DeepEqual(search, job) {
		t.Fatalf("second purchase changed existing search: %+v", search)
	}
	currentPath := "/v1/inventory/current?quantity_unit=piece&name=" + url.QueryEscape(productName)
	current := decode[nutrition.CurrentInventory](t, request(handler, http.MethodGet, currentPath, "", ""), http.StatusOK)
	if current.MinQuantityMilli == nil || *current.MinQuantityMilli != 3_000 || current.MaxQuantityMilli == nil || *current.MaxQuantityMilli != 3_000 {
		t.Fatalf("current inventory = %+v", current)
	}
	var receipts, meals int
	if err := pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM food_receipts), (SELECT count(*) FROM meals)`).Scan(&receipts, &meals); err != nil || receipts != 0 || meals != 0 {
		t.Fatalf("unexpected collateral writes: receipts=%d meals=%d error=%v", receipts, meals, err)
	}
}
