package httpapi

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"lately/internal/nutrition"
)

const duplicateReceiptBase = `{
	"fiscal_identity":{"fn":"12345","fd":"42","fp":"67890"},
	"purchased_at":"2001-01-02T03:04:05Z",
	"store_name":"Synthetic shop",
	"items":[
		{"name":"Synthetic yogurt","quantity_milli":2000,"quantity_unit":"piece","line_total_kopecks":0,
			"identity":{"variant":{"brand":"Synthetic brand","name":"Synthetic yogurt","package_quantity_milli":150000,"package_unit":"g"}}},
		{"name":"Synthetic sample","quantity_milli":1500,"quantity_unit":"g","line_total_kopecks":null,"identity":null}
	]
}`

func TestReceiptRejectsDuplicateJSONFields(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})

	for _, test := range []struct {
		name, original, replacement string
	}{
		{"root", `"store_name":"Synthetic shop"`, `"store_name":"Changed shop","store_name":"Synthetic shop"`},
		{"same value", `"store_name":"Synthetic shop"`, `"store_name":"Synthetic shop","store_name":"Synthetic shop"`},
		{"fiscal identity", `"fn":"12345"`, `"fn":"99999","fn":"12345"`},
		{"repeated nested object", `"fiscal_identity":{`, `"fiscal_identity":{"fn":"99999"},"fiscal_identity":{`},
		{"position quantity", `"quantity_milli":2000`, `"quantity_milli":1000,"quantity_milli":2000`},
		{"escaped position name", `"name":"Synthetic yogurt"`, `"na\u006de":"Different item","name":"Synthetic yogurt"`},
		{"package size case fold", `"package_quantity_milli":150000`, `"PACKAGE_QUANTITY_MILLI":300000,"package_quantity_milli":150000`},
		{"Unicode fold", `"store_name":"Synthetic shop"`, `"ſtore_name":"Changed shop","store_name":"Synthetic shop"`},
		{"Unicode Kelvin fold", `"line_total_kopecks":0`, `"line_total_Kopecks":100,"line_total_kopecks":0`},
		{"null then value", `"line_total_kopecks":0`, `"line_total_kopecks":null,"line_total_kopecks":0`},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := strings.Replace(duplicateReceiptBase, test.original, test.replacement, 1)
			if body == duplicateReceiptBase {
				t.Fatal("duplicate case did not change fixture")
			}
			result := request(handler, http.MethodPost, "/v1/receipts", "", body)
			var receipts, items, lots int
			if err := pool.QueryRow(t.Context(), `SELECT
				(SELECT count(*) FROM food_receipts WHERE account_id=$1),
				(SELECT count(*) FROM food_receipt_items WHERE account_id=$1),
				(SELECT count(*) FROM inventory_lots WHERE account_id=$1)`, owner).Scan(&receipts, &items, &lots); err != nil {
				t.Fatal(err)
			}
			if receipts != 0 || items != 0 || lots != 0 {
				t.Errorf("ambiguous request wrote receipts=%d items=%d lots=%d", receipts, items, lots)
			}
			expectStockError(t, result, http.StatusBadRequest, "invalid_request", "body")
		})
	}
}

func TestStockLotRejectsDuplicateJSONFields(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	receipt := decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", duplicateReceiptBase), http.StatusCreated)

	for _, test := range []struct {
		name, body string
	}{
		{"receipt id", fmt.Sprintf(`{"receipt_id":"00000000-0000-0000-0000-000000000001","receipt_id":%q,"item_position":1}`, receipt.ID)},
		{"position", fmt.Sprintf(`{"receipt_id":%q,"item_position":1,"item_position":2}`, receipt.ID)},
		{"escaped position", fmt.Sprintf(`{"receipt_id":%q,"item_positio\u006e":1,"item_position":2}`, receipt.ID)},
		{"case fold", fmt.Sprintf(`{"receipt_id":%q,"ITEM_POSITION":1,"item_position":2}`, receipt.ID)},
		{"same position", fmt.Sprintf(`{"receipt_id":%q,"item_position":1,"item_position":1}`, receipt.ID)},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := request(handler, http.MethodPost, lotsPath, "", test.body)
			var lots int
			if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM inventory_lots WHERE account_id=$1", owner).Scan(&lots); err != nil {
				t.Fatal(err)
			}
			if lots != 0 {
				t.Errorf("ambiguous request created %d lots", lots)
			}
			expectStockError(t, result, http.StatusBadRequest, "invalid_request", "body")
		})
	}
}

func TestReceiptAndStockLotUniqueJSONFieldsKeepReplay(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})

	// A single case-insensitive alias is legal, and the same field names in
	// distinct item objects must not count as duplicates.
	body := strings.Replace(duplicateReceiptBase, `"store_name"`, `"STORE_NAME"`, 1)
	receipt := decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", body), http.StatusCreated)
	if len(receipt.Items) != 2 || receipt.StoreName != "Synthetic shop" ||
		receipt.Items[0].QuantityMilli != 2000 || receipt.Items[0].Identity == nil ||
		receipt.Items[0].Identity.Variant == nil || receipt.Items[0].Identity.Variant.PackageQuantityMilli != 150000 ||
		receipt.Items[0].LineTotalKopecks == nil || *receipt.Items[0].LineTotalKopecks != 0 ||
		receipt.Items[1].QuantityMilli != 1500 || receipt.Items[1].Identity != nil || receipt.Items[1].LineTotalKopecks != nil {
		t.Fatalf("legitimate receipt was changed: %+v", receipt)
	}
	firstBody := fmt.Sprintf(`{"receipt_id":%q,"ITEM_POSITION":1}`, receipt.ID)
	first := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", firstBody), http.StatusCreated)
	secondBody := stockReceiptBody(receipt.ID, 2)
	second := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", secondBody), http.StatusCreated)
	if first.ID == second.ID || first.ReceiptID != receipt.ID || first.ItemPosition != 1 || first.RemainingQuantityMilli != 2000 ||
		second.ReceiptID != receipt.ID || second.ItemPosition != 2 || second.RemainingQuantityMilli != 1500 {
		t.Fatalf("receipt positions were not separated: %+v %+v", first, second)
	}

	mealBody := stockMealBody(first.ID, 1000, "piece")
	meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "synthetic-duplicate-field-debit", mealBody), http.StatusCreated)
	replayedMeal := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "synthetic-duplicate-field-debit", mealBody), http.StatusCreated)
	if !reflect.DeepEqual(replayedMeal, meal) {
		t.Fatalf("meal replay changed: %+v, want %+v", replayedMeal, meal)
	}
	replayedReceipt := decode[nutrition.Receipt](t, request(handler, http.MethodPost, "/v1/receipts", "", body), http.StatusOK)
	if !reflect.DeepEqual(replayedReceipt, receipt) {
		t.Fatalf("receipt replay changed: %+v, want %+v", replayedReceipt, receipt)
	}
	replayedLot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", firstBody), http.StatusOK)
	if replayedLot.ID != first.ID || replayedLot.ReceivedQuantityMilli != 2000 || replayedLot.RemainingQuantityMilli != 1000 {
		t.Fatalf("arrival replay restored consumed stock: %+v", replayedLot)
	}
	expectStockBalance(t, handler, second.ID, 1500)
	expectStockMealWrites(t, pool, 1)

	var receipts, items, lots int
	if err := pool.QueryRow(t.Context(), `SELECT
		(SELECT count(*) FROM food_receipts WHERE account_id=$1),
		(SELECT count(*) FROM food_receipt_items WHERE account_id=$1),
		(SELECT count(*) FROM inventory_lots WHERE account_id=$1)`, owner).Scan(&receipts, &items, &lots); err != nil ||
		receipts != 1 || items != 2 || lots != 2 {
		t.Fatalf("unexpected writes: receipts=%d items=%d lots=%d, error=%v", receipts, items, lots, err)
	}
}
