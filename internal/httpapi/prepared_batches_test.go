package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func preparedBatchBody(t *testing.T, name string, yieldGrams *int, ingredients ...nutrition.StockDebit) string {
	t.Helper()
	body, err := json.Marshal(nutrition.CreatePreparedBatch{Name: name, YieldGrams: yieldGrams, Ingredients: ingredients})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestPreparedBatchHTTPCreateReadAndReplay(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	receipt := stockTestReceipt(t, handler, time.Now().Add(-time.Hour))
	first := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	second := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 2)), http.StatusCreated)
	count := decode[nutrition.StockCount](t, request(handler, http.MethodPost, stockCountsPath, "",
		stockCountBody(receipt.Items[0].Name, 3000, first.QuantityUnit, first.ReceivedAt)), http.StatusCreated)
	ingredients := []nutrition.StockDebit{
		{LotID: first.ID, QuantityMilli: first.ReceivedQuantityMilli, QuantityUnit: first.QuantityUnit},
		{LotID: second.ID, QuantityMilli: 700, QuantityUnit: second.QuantityUnit},
	}
	body := preparedBatchBody(t, "  Рис с овощами  ", new(450), ingredients...)
	expectStockError(t, requestWithToken(handler, "", http.MethodPost, preparedBatchesPath, "prepare", body),
		http.StatusUnauthorized, "unauthorized", "")
	expectStockError(t, request(other, http.MethodPost, preparedBatchesPath, "prepare", body),
		http.StatusNotFound, "stock_lot_not_found", "")

	created := request(handler, http.MethodPost, preparedBatchesPath, "prepare", body)
	batch := decode[nutrition.PreparedBatch](t, created, http.StatusCreated)
	path := preparedBatchesPath + "/" + batch.ID
	if created.Header().Get("Location") != path || created.Header().Get("Cache-Control") != "no-store" || batch.ID == "" || batch.PreparedAt.IsZero() ||
		batch.Name != "Рис с овощами" || batch.YieldGrams == nil || *batch.YieldGrams != 450 ||
		batch.RemainingFraction.Numerator != 1 || batch.RemainingFraction.Denominator != 1 || !reflect.DeepEqual(batch.Ingredients, ingredients) {
		t.Fatalf("unexpected batch result or headers: %+v, %v", batch, created.Header())
	}
	expectStockError(t, requestWithToken(handler, "", http.MethodGet, path, "", ""), http.StatusUnauthorized, "unauthorized", "")
	expectStockError(t, request(other, http.MethodGet, path, "", ""), http.StatusNotFound, "prepared_batch_not_found", "")
	expectStockError(t, request(handler, http.MethodGet, preparedBatchesPath+"/bad-uuid", "", ""), http.StatusNotFound, "prepared_batch_not_found", "")
	expectStockError(t, request(handler, http.MethodGet, preparedBatchesPath+"/ac287016-4f2b-4b15-8b44-80394af36c33", "", ""),
		http.StatusNotFound, "prepared_batch_not_found", "")
	read := decode[nutrition.PreparedBatch](t, request(handler, http.MethodGet, preparedBatchesPath+"/"+strings.ToUpper(batch.ID), "", ""), http.StatusOK)
	if !reflect.DeepEqual(read, batch) {
		t.Fatalf("read batch = %+v, want %+v", read, batch)
	}

	canonicalReplay := strings.Replace(body, first.ID, strings.ToUpper(first.ID), 1)
	canonicalReplay = strings.Replace(canonicalReplay, "  Рис с овощами  ", "Рис с овощами", 1)
	replay := request(handler, http.MethodPost, preparedBatchesPath, "prepare", canonicalReplay)
	if saved := decode[nutrition.PreparedBatch](t, replay, http.StatusCreated); !reflect.DeepEqual(saved, batch) || replay.Header().Get("Location") != path {
		t.Fatalf("repeat after depletion changed batch or Location: %+v, %v", saved, replay.Header())
	}
	expectStockError(t, request(handler, http.MethodPost, preparedBatchesPath, "prepare",
		preparedBatchBody(t, "Рис с овощами", new(451), ingredients...)), http.StatusConflict, "operation_id_reused", "")
	expectStockError(t, request(handler, http.MethodPost, preparedBatchesPath, "prepare",
		preparedBatchBody(t, "Рис с овощами", new(450), ingredients[1], ingredients[0])), http.StatusConflict, "operation_id_reused", "")
	expectStockBalance(t, handler, first.ID, 0)
	expectStockBalance(t, handler, second.ID, 800)
	expectCurrentInventory(t, request(handler, http.MethodGet, currentInventoryPath(receipt.Items[0].Name, first.QuantityUnit), "", ""),
		"calculated", new(int64(1000)), new(int64(1000)), new(int64(1000)), &count)
	expectStockMealWrites(t, pool, 0)
	if saved := decode[nutrition.Receipt](t, request(handler, http.MethodGet, "/v1/receipts/"+receipt.ID, "", ""), http.StatusOK); !reflect.DeepEqual(saved, receipt) {
		t.Fatalf("preparation changed the receipt: %+v, want %+v", saved, receipt)
	}
}

func TestPreparedBatchHTTPValidationAndAtomicDebit(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	receipt := stockTestReceipt(t, handler, time.Now().Add(-time.Hour))
	first := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	second := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 2)), http.StatusCreated)
	ingredient := nutrition.StockDebit{LotID: first.ID, QuantityMilli: 1000, QuantityUnit: first.QuantityUnit}
	duplicate := ingredient
	duplicate.LotID = strings.ToUpper(duplicate.LotID)
	goodBody := preparedBatchBody(t, "Партия", nil, ingredient)
	for _, test := range []struct{ body, field string }{
		{`null`, "body"},
		{goodBody + " true", "body"},
		{goodBody + strings.Repeat(" ", preparedBatchBodyLimitBytes), "body"},
		{strings.Replace(goodBody, `"lot_id":`, `"unknown":true,"lot_id":`, 1), "body"},
		{preparedBatchBody(t, " ", nil, ingredient), "name"},
		{preparedBatchBody(t, "Партия", new(0), ingredient), "yield_grams"},
		{preparedBatchBody(t, "Партия", nil), "ingredients"},
		{preparedBatchBody(t, "Партия", nil, ingredient, duplicate), "ingredients"},
		{strings.Replace(goodBody, first.ID, "bad-uuid", 1), "ingredients"},
	} {
		expectStockError(t, request(handler, http.MethodPost, preparedBatchesPath, "prepare", test.body),
			http.StatusBadRequest, "invalid_request", test.field)
	}
	expectStockError(t, request(handler, http.MethodPost, preparedBatchesPath, "", goodBody), http.StatusBadRequest, "invalid_request", "Idempotency-Key")
	for _, test := range []struct {
		secondIngredient nutrition.StockDebit
		status           int
		code             string
	}{
		{nutrition.StockDebit{LotID: second.ID, QuantityMilli: 1, QuantityUnit: first.QuantityUnit}, http.StatusConflict, "stock_unit_mismatch"},
		{nutrition.StockDebit{LotID: second.ID, QuantityMilli: second.ReceivedQuantityMilli + 1, QuantityUnit: second.QuantityUnit}, http.StatusConflict, "insufficient_stock"},
		{nutrition.StockDebit{LotID: "ac287016-4f2b-4b15-8b44-80394af36c33", QuantityMilli: 1, QuantityUnit: second.QuantityUnit}, http.StatusNotFound, "stock_lot_not_found"},
	} {
		failed := request(handler, http.MethodPost, preparedBatchesPath, "prepare", preparedBatchBody(t, "Партия", nil, ingredient, test.secondIngredient))
		expectStockError(t, failed, test.status, test.code, "")
		if got := failed.Header().Get("Location"); got != "" {
			t.Fatalf("failed preparation has Location %q", got)
		}
		expectStockBalance(t, handler, first.ID, first.ReceivedQuantityMilli)
		expectStockBalance(t, handler, second.ID, second.ReceivedQuantityMilli)
	}
	created := request(handler, http.MethodPost, preparedBatchesPath, "prepare", goodBody)
	for _, response := range []map[string]json.RawMessage{
		decode[map[string]json.RawMessage](t, created, http.StatusCreated),
		decode[map[string]json.RawMessage](t, request(handler, http.MethodGet, created.Header().Get("Location"), "", ""), http.StatusOK),
	} {
		if _, haveYield := response["yield_grams"]; haveYield {
			t.Fatalf("unknown yield is present: %s", response["yield_grams"])
		}
	}
	expectStockBalance(t, handler, first.ID, first.ReceivedQuantityMilli-ingredient.QuantityMilli)
	expectStockMealWrites(t, pool, 0)
}

func TestPreparedBatchHTTPHandlesMaximumIngredients(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	items := make([]nutrition.ReceiptItem, 100)
	for i := range items {
		items[i] = nutrition.ReceiptItem{Name: fmt.Sprintf("Ингредиент %d", i+1), QuantityMilli: 1000, QuantityUnit: "piece"}
	}
	receipt, _, err := store.CreateReceipt(t.Context(), owner, nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "1", FD: "2", FP: "3"},
		PurchasedAt:    time.Now().Add(-time.Hour),
		Items:          items,
	})
	if err != nil {
		t.Fatal(err)
	}
	ingredients := make([]nutrition.StockDebit, 0, len(items)+1)
	for i := range items {
		lot, _, err := store.ReceiveStockLot(t.Context(), owner, nutrition.ReceiveStockLot{ReceiptID: receipt.ID, ItemPosition: i + 1})
		if err != nil {
			t.Fatal(err)
		}
		ingredients = append(ingredients, nutrition.StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"})
	}
	extra := nutrition.StockDebit{LotID: "ac287016-4f2b-4b15-8b44-80394af36c33", QuantityMilli: 1000, QuantityUnit: "piece"}
	tooMany := preparedBatchBody(t, "Партия", nil, append(ingredients, extra)...)
	expectStockError(t, request(handler, http.MethodPost, preparedBatchesPath, "cooking", tooMany), http.StatusBadRequest, "invalid_request", "ingredients")
	body := preparedBatchBody(t, "Партия", nil, ingredients...)
	if len(body) <= 4096 {
		t.Fatalf("fixture does not exercise the larger request limit: %d bytes", len(body))
	}
	created := decode[nutrition.PreparedBatch](t, request(handler, http.MethodPost, preparedBatchesPath, "cooking", body), http.StatusCreated)
	if !reflect.DeepEqual(created.Ingredients, ingredients) {
		t.Fatalf("saved %d ingredient lines, want %d in request order", len(created.Ingredients), len(ingredients))
	}
}
