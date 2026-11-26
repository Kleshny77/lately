package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func preparedPortionFixture(t *testing.T, store *nutrition.Store, handler http.Handler, yield *int) nutrition.PreparedBatch {
	t.Helper()
	identity := &nutrition.ProductIdentity{GTIN: "4006381333931"}
	product, err := store.CreateProductCard(t.Context(), owner, nutrition.CreateProduct{Name: "Тестовый рис", Identity: identity})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.RecordProductComposition(t.Context(), owner, product.ID, nutrition.ProductCompositionInput{
		SourceURL: "https://example.test/ingredients/rice",
		Nutrients: []nutrition.ProductNutrientInput{{
			NutrientCode: "protein", AmountMilli: new(int64(7000)), Unit: "g", BasisMilli: 100000, BasisUnit: "g",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	receipt, _, err := store.CreateReceipt(t.Context(), owner, nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "1", FD: "2", FP: "3"}, PurchasedAt: time.Now().Add(-time.Hour),
		Items: []nutrition.ReceiptItem{{Name: product.Name, Identity: identity, QuantityMilli: 250000, QuantityUnit: "g"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	lot := decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	batch := decode[nutrition.PreparedBatch](t, request(handler, http.MethodPost, preparedBatchesPath, "cook",
		preparedBatchBody(t, "Рис", yield, nutrition.StockDebit{LotID: lot.ID, QuantityMilli: 250000, QuantityUnit: "g"})), http.StatusCreated)
	expectStockBalance(t, handler, lot.ID, 0)
	return batch
}

func preparedPortionBody(basis string, numerator, denominator int64) string {
	return fmt.Sprintf(`{"date":"2026-11-24","basis":%q,"fraction":{"numerator":%d,"denominator":%d}}`, basis, numerator, denominator)
}

func expectPreparedBatchFraction(t *testing.T, handler http.Handler, batchID string, numerator, denominator int64) {
	t.Helper()
	batch := decode[nutrition.PreparedBatch](t, request(handler, http.MethodGet, preparedBatchesPath+"/"+batchID, "", ""), http.StatusOK)
	if got := batch.RemainingFraction; got.Numerator != numerator || got.Denominator != denominator {
		t.Fatalf("remaining fraction = %+v, want %d/%d", got, numerator, denominator)
	}
}

func TestPreparedPortionHTTPFractionsSyncAndUndo(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	batch := preparedPortionFixture(t, store, handler, nil)
	path := preparedBatchesPath + "/" + batch.ID + "/portions"
	before := decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, "/v1/sync/snapshot", "", ""), http.StatusOK)
	if before.Cursor != 0 || len(before.Meals) != 0 {
		t.Fatalf("preparation recorded meals: %+v", before)
	}

	whole := request(handler, http.MethodPost, path, "eat-whole", preparedPortionBody("whole", 1, 5))
	first := decode[nutrition.Meal](t, whole, http.StatusCreated)
	remaining := request(handler, http.MethodPost, path, "eat-remaining", preparedPortionBody("remaining", 1, 2))
	second := decode[nutrition.Meal](t, remaining, http.StatusCreated)
	for i, test := range []struct {
		meal         nutrition.Meal
		response     *httptest.ResponseRecorder
		numerator    int64
		proteinMilli int
	}{
		{first, whole, 1, 3500},
		{second, remaining, 2, 7000},
	} {
		meal := test.meal
		if meal.ID == "" || meal.Date != "2026-11-24" || meal.Name != batch.Name || meal.Revision != 1 || meal.RecordedAt.IsZero() ||
			meal.PreparedPortion == nil || meal.PreparedPortion.BatchID != batch.ID ||
			meal.PreparedPortion.Fraction.Numerator != test.numerator || meal.PreparedPortion.Fraction.Denominator != 5 ||
			meal.Grams != 0 || meal.ProteinMgPer100g != nil || meal.ProteinMg == nil || *meal.ProteinMg != test.proteinMilli ||
			test.response.Header().Get("Location") != "/v1/meals/"+meal.ID || test.response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected portion %d: %+v, %s", i+1, meal, test.response.Body)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(test.response.Body.Bytes(), &fields); err != nil {
			t.Fatal(err)
		}
		if value, present := fields["grams"]; present {
			t.Fatalf("unknown mass was included: %s", value)
		}
	}
	expectPreparedBatchFraction(t, handler, batch.ID, 2, 5)
	uppercasePath := preparedBatchesPath + "/" + strings.ToUpper(batch.ID) + "/portions"
	replayed := request(handler, http.MethodPost, uppercasePath, "eat-remaining", preparedPortionBody("remaining", 2, 4))
	if meal := decode[nutrition.Meal](t, replayed, http.StatusCreated); !reflect.DeepEqual(meal, second) ||
		replayed.Header().Get("Location") != remaining.Header().Get("Location") {
		t.Fatalf("equivalent retry differs: %+v, %v", meal, replayed.Header())
	}
	expectStockError(t, request(handler, http.MethodPost, path, "eat-remaining", preparedPortionBody("whole", 1, 2)),
		http.StatusConflict, "operation_id_reused", "")
	expectStockError(t, request(handler, http.MethodPost, path, "eat-too-much", preparedPortionBody("whole", 1, 2)),
		http.StatusConflict, "insufficient_prepared_batch", "")
	expectPreparedBatchFraction(t, handler, batch.ID, 2, 5)
	mealPath := remaining.Header().Get("Location")
	if read := decode[nutrition.Meal](t, request(handler, http.MethodGet, mealPath, "", ""), http.StatusOK); !reflect.DeepEqual(read, second) {
		t.Fatalf("read %+v, want %+v", read, second)
	}
	expectStockError(t, request(handler, http.MethodPatch, mealPath+"/portion", "edit-weight", `{"grams":50,"revision":1}`),
		http.StatusConflict, "prepared_portion_requires_fraction", "")
	if history := decode[[]nutrition.Meal](t, request(handler, http.MethodGet, mealPath+"/revisions", "", ""), http.StatusOK); !reflect.DeepEqual(history, []nutrition.Meal{second}) {
		t.Fatalf("unexpected history: %+v", history)
	}
	changes := decode[nutrition.SyncPage](t, request(handler, http.MethodGet, "/v1/sync/changes?after=0", "", ""), http.StatusOK)
	if changes.Cursor != 2 || changes.HasMore || len(changes.Changes) != 2 {
		t.Fatalf("unexpected change page: %+v", changes)
	}
	for i, meal := range []nutrition.Meal{first, second} {
		change := changes.Changes[i]
		if change.Cursor != int64(i+1) || change.Kind != "upsert" || change.MealID != meal.ID || !reflect.DeepEqual(change.Meal, &meal) {
			t.Fatalf("unexpected change: %+v", change)
		}
	}
	snapshot := decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, "/v1/sync/snapshot", "", ""), http.StatusOK)
	if snapshot.Cursor != 2 || len(snapshot.Meals) != 2 {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	wantMeals := map[string]nutrition.Meal{first.ID: first, second.ID: second}
	for _, meal := range snapshot.Meals {
		if !reflect.DeepEqual(meal, wantMeals[meal.ID]) {
			t.Fatalf("snapshot meal differs: %+v", meal)
		}
	}

	key := syntheticMCPToken(mcpReadTokenPrefix)
	hash := sha256.Sum256([]byte(key))
	server := httptest.NewServer(NewMealMCPHandler(store, owner, &hash, nil))
	t.Cleanup(server.Close)
	client, err := mealMCPClient(t.Context(), server.URL, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	toolResult := callMCPTool(t, client, "get_meal", map[string]any{"meal_id": second.ID})
	want := decode[map[string]any](t, request(handler, http.MethodGet, mealPath, "", ""), http.StatusOK)
	if toolResult.IsError || !reflect.DeepEqual(toolResult.StructuredContent, want) {
		t.Fatalf("existing MCP read differs from REST: %+v, want %+v", toolResult, want)
	}

	decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "ordinary-meal", create), http.StatusCreated)
	summary := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK)
	if summary.MealCount != 3 || summary.ProteinCount != 3 || summary.KnownProtein == nil || *summary.KnownProtein != 17500 {
		t.Fatalf("unexpected combined summary: %+v", summary)
	}
	for range 2 {
		expectStatus(t, request(handler, http.MethodDelete, mealPath+"?revision=1", "undo-portion", ""), http.StatusNoContent)
	}
	expectPreparedBatchFraction(t, handler, batch.ID, 4, 5)
	expectStockBalance(t, handler, batch.Ingredients[0].LotID, 0)
	deleted := decode[nutrition.SyncPage](t, request(handler, http.MethodGet, "/v1/sync/changes?after=3", "", ""), http.StatusOK)
	if deleted.Cursor != 4 || len(deleted.Changes) != 1 || deleted.Changes[0].Kind != "delete" || deleted.Changes[0].MealID != second.ID {
		t.Fatalf("deletion recorded unexpected changes: %+v", deleted)
	}
}

func TestPreparedPortionHTTPValidationAndLimits(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	batch := preparedPortionFixture(t, store, handler, new(703))
	path := preparedBatchesPath + "/" + batch.ID + "/portions"
	valid := preparedPortionBody("whole", 1, 2)
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodPost, path, "portion", valid))
	expectStockError(t, request(other, http.MethodPost, path, "portion", valid), http.StatusNotFound, "prepared_batch_not_found", "")
	expectStockError(t, request(handler, http.MethodPost, preparedBatchesPath+"/bad-uuid/portions", "portion", valid),
		http.StatusNotFound, "prepared_batch_not_found", "")
	expectStockError(t, request(handler, http.MethodPost, path, "", valid), http.StatusBadRequest, "invalid_request", "Idempotency-Key")
	for _, test := range []struct{ body, field string }{
		{`null`, "body"},
		{valid + " false", "body"},
		{strings.Replace(valid, `"numerator":`, `"unknown":true,"numerator":`, 1), "body"},
		{strings.Replace(valid, "2026-11-24", "2026-02-30", 1), "date"},
		{preparedPortionBody("weight", 1, 2), "basis"},
		{preparedPortionBody("whole", 0, 1), "fraction"},
		{preparedPortionBody("whole", 1, 0), "fraction"},
		{preparedPortionBody("whole", 3, 2), "fraction"},
		{preparedPortionBody("whole", 1, 9007199254740992), "fraction"},
	} {
		expectStockError(t, request(handler, http.MethodPost, path, "portion", test.body), http.StatusBadRequest, "invalid_request", test.field)
	}
	meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, path, "portion", preparedPortionBody("whole", 1, 1)), http.StatusCreated)
	if meal.Grams != 703 || meal.ProteinMg == nil || *meal.ProteinMg != 17500 {
		t.Fatalf("weighted portion lost mass or protein: %+v", meal)
	}
	expectPreparedBatchFraction(t, handler, batch.ID, 0, 1)
	expectStockError(t, request(handler, http.MethodPost, path, "exhausted", valid), http.StatusConflict, "insufficient_prepared_batch", "")
	if replay := decode[nutrition.Meal](t, request(handler, http.MethodPost, path, "portion", preparedPortionBody("whole", 2, 2)), http.StatusCreated); !reflect.DeepEqual(replay, meal) {
		t.Fatalf("retry on empty batch changed result: %+v", replay)
	}
	expectStatus(t, request(handler, http.MethodDelete, "/v1/meals/"+meal.ID+"?revision=1", "undo-all", ""), http.StatusNoContent)
	const maxFraction = 9007199254740991
	tiny := request(handler, http.MethodPost, path, "tiny", preparedPortionBody("whole", 1, maxFraction))
	body := decode[map[string]json.RawMessage](t, tiny, http.StatusCreated)
	if _, present := body["grams"]; present || string(body["protein_mg"]) != "0" {
		t.Fatalf("tiny portion should retain known zero protein and omit rounded mass: %s", tiny.Body)
	}
	expectStockError(t, request(handler, http.MethodPost, path, "too-fine", valid), http.StatusConflict, "prepared_fraction_limit", "")
	expectPreparedBatchFraction(t, handler, batch.ID, maxFraction-1, maxFraction)
}
