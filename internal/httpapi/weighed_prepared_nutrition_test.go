package httpapi

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"lately/internal/nutrition"
)

const weighedMealDate = "2026-11-24"

func weighedIngredientComposition(energy, protein int64, second bool) []nutrition.ProductNutrientInput {
	energyUnit, iodineUnit, iodine := "kcal", "ug", int64(10000)
	fat, carbohydrates := int64(2000), int64(8000)
	b12 := int64(200)
	if second {
		energyUnit, iodineUnit, iodine = "kj", "mg", 20
		fat, carbohydrates = 6000, 20000
		b12 = 0
	}
	row := func(code, unit string, amount int64) nutrition.ProductNutrientInput {
		return nutrition.ProductNutrientInput{
			NutrientCode: code, Unit: unit, BasisUnit: "g", BasisMilli: 100000, AmountMilli: &amount,
		}
	}
	rows := []nutrition.ProductNutrientInput{
		row("energy", energyUnit, energy),
		row("protein", "g", protein),
		row("fat", "g", fat),
		row("carbohydrate", "g", carbohydrates),
		row("iodine", iodineUnit, iodine),
		row("fiber", "g", 0),
		row("vitamin_b12", "ug", b12),
	}
	if !second {
		rows = append(rows, row("iron", "mg", 2000))
	}
	return rows
}

func publishWeighedTestComposition(t *testing.T, store *nutrition.Store, productID string, rows []nutrition.ProductNutrientInput) {
	t.Helper()
	if _, err := store.RecordProductComposition(t.Context(), owner, productID, nutrition.ProductCompositionInput{
		SourceURL: "https://example.test/recipe/ingredient", Nutrients: rows,
	}); err != nil {
		t.Fatal(err)
	}
}

func weighedBatchFixture(t *testing.T, store *nutrition.Store, rest http.Handler, yield *int) (nutrition.PreparedBatch, string) {
	t.Helper()
	firstIdentity := &nutrition.ProductIdentity{GTIN: "4006381333931"}
	secondIdentity := &nutrition.ProductIdentity{GTIN: "5901234123457"}
	product := func(name string, identity *nutrition.ProductIdentity) nutrition.Product {
		t.Helper()
		result, err := store.CreateProductCard(t.Context(), owner, nutrition.CreateProduct{Name: name, Identity: identity})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := product("Первый тестовый ингредиент", firstIdentity)
	second := product("Второй тестовый ингредиент", secondIdentity)
	publishWeighedTestComposition(t, store, first.ID, weighedIngredientComposition(100000, 10000, false))
	publishWeighedTestComposition(t, store, second.ID, weighedIngredientComposition(836800, 20000, true))
	receipt, _, err := store.CreateReceipt(t.Context(), owner, nutrition.CreateReceipt{
		FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "11", FD: "22", FP: "33"},
		PurchasedAt:    time.Now().Add(-time.Hour),
		Items: []nutrition.ReceiptItem{
			{Name: first.Name, Identity: firstIdentity, QuantityMilli: 800000, QuantityUnit: "g"},
			{Name: second.Name, Identity: secondIdentity, QuantityMilli: 400000, QuantityUnit: "g"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	lot := func(position int) nutrition.StockLot {
		t.Helper()
		return decode[nutrition.StockLot](t, request(rest, http.MethodPost, lotsPath, "", stockReceiptBody(receipt.ID, position)), http.StatusCreated)
	}
	a, b := lot(1), lot(2)
	batch := decode[nutrition.PreparedBatch](t, request(rest, http.MethodPost, preparedBatchesPath, "cook-weighed-recipe",
		preparedBatchBody(t, "Тестовое готовое блюдо", yield,
			nutrition.StockDebit{LotID: a.ID, QuantityMilli: 800000, QuantityUnit: "g"},
			nutrition.StockDebit{LotID: b.ID, QuantityMilli: 400000, QuantityUnit: "g"})), http.StatusCreated)
	return batch, first.ID
}

func expectPreparedNutrition(t *testing.T, handler http.Handler, meal nutrition.Meal, energy, protein, fat, carbs, iodine, b12 string) {
	t.Helper()
	path := "/v1/meals/" + meal.ID + "/prepared-nutrients"
	response := request(handler, http.MethodGet, path, "", "")
	overview := decode[struct {
		MealID    string `json:"meal_id"`
		Revision  int64  `json:"revision"`
		Nutrients []struct {
			Code   string `json:"nutrient_code"`
			Unit   string `json:"unit"`
			Amount string `json:"amount"`
		} `json:"nutrients"`
	}](t, response, http.StatusOK)
	got := make(map[string][2]string, len(overview.Nutrients))
	for _, row := range overview.Nutrients {
		got[row.Code] = [2]string{row.Amount, row.Unit}
	}
	want := map[string][2]string{
		"energy": {energy, "kcal"}, "protein": {protein, "g"}, "fat": {fat, "g"},
		"carbohydrate": {carbs, "g"}, "iodine": {iodine, "g"}, "fiber": {"0", "g"}, "vitamin_b12": {b12, "g"},
	}
	if overview.MealID != meal.ID || overview.Revision != meal.Revision || len(overview.Nutrients) != len(want) ||
		!reflect.DeepEqual(got, want) || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("prepared nutrition differs: %s", response.Body)
	}
}

func expectWeighedBatchReports(t *testing.T, rest http.Handler, meal nutrition.Meal, energy, protein, fat, carbs string) {
	t.Helper()
	week := decode[nutrition.WeekSummary](t, request(rest, http.MethodGet, "/v1/nutrition/weeks/"+weighedMealDate, "", ""), http.StatusOK)
	last := week.Days[len(week.Days)-1]
	if last.MealsWithEnergy != 1 || last.KnownEnergyKcal == nil || *last.KnownEnergyKcal != energy {
		t.Fatalf("week does not include prepared energy: %+v", last)
	}
	path := "/v1/nutrition/food-days/" + weighedMealDate + "/overview"
	overview := decode[nutrition.WakeFoodDayOverview](t, request(rest, http.MethodGet, path, "", ""), http.StatusOK)
	if !reflect.DeepEqual(overview.Summary, last) || len(overview.Meals) != 1 ||
		overview.Meals[0].ID != meal.ID || overview.Meals[0].EnergyKcal == nil || *overview.Meals[0].EnergyKcal != energy {
		t.Fatalf("food day differs from the same prepared meal and nutrient total: %+v", overview)
	}
	csvPath := fmt.Sprintf("/v1/meals/export.csv?from=%s&to=%s", weighedMealDate, weighedMealDate)
	response := request(rest, http.MethodGet, csvPath, "", "")
	expectStatus(t, response, http.StatusOK)
	rows, err := csv.NewReader(response.Body).ReadAll()
	if err != nil || len(rows) != 2 {
		t.Fatalf("unexpected CSV: %q, %v", rows, err)
	}
	fields := map[string]string{}
	for index, name := range rows[0] {
		fields[name] = rows[1][index]
	}
	for name, want := range map[string]string{"meal_id": meal.ID, "energy_kcal": energy,
		"protein_g": protein, "fat_g": fat, "carbohydrate_g": carbs} {
		if fields[name] != want {
			t.Fatalf("CSV %s = %q, want %q", name, fields[name], want)
		}
	}
}

func TestWeighedPreparedNutritionHTTPAndMCPLifecycle(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	rest := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	batch, product := weighedBatchFixture(t, store, rest, new(800))
	path := preparedBatchesPath + "/" + batch.ID + "/portions"
	const createBody = `{"date":"2026-11-24","grams":200}`
	const adjustBody = `{"revision":1,"grams":100}`
	created := decode[nutrition.Meal](t, request(rest, http.MethodPost, path, "weighed-create", createBody), http.StatusCreated)
	if created.Grams != 200 || created.Revision != 1 || created.ProteinMg == nil || *created.ProteinMg != 40000 ||
		created.PreparedPortion == nil || created.PreparedPortion.Fraction != (nutrition.PreparedBatchFraction{Numerator: 1, Denominator: 4}) {
		t.Fatalf("weighed portion differs: %+v", created)
	}
	expectPreparedBatchFraction(t, rest, batch.ID, 3, 4)
	expectPreparedNutrition(t, rest, created, "400", "40", "10", "36", "0.00004", "0.0000004")
	expectWeighedBatchReports(t, rest, created, "400", "40", "10", "36")

	mealPath := "/v1/meals/" + created.ID
	adjusted := decode[nutrition.Meal](t, request(rest, http.MethodPatch, mealPath+"/prepared-portion", "weighed-adjust", adjustBody), http.StatusOK)
	if adjusted.ID != created.ID || adjusted.Date != created.Date || !adjusted.RecordedAt.Equal(created.RecordedAt) ||
		adjusted.Revision != 2 || adjusted.Grams != 100 || adjusted.ProteinMg == nil || *adjusted.ProteinMg != 20000 ||
		adjusted.PreparedPortion == nil || adjusted.PreparedPortion.Fraction != (nutrition.PreparedBatchFraction{Numerator: 1, Denominator: 8}) {
		t.Fatalf("weighed correction differs: %+v", adjusted)
	}
	expectPreparedBatchFraction(t, rest, batch.ID, 7, 8)
	expectPreparedNutrition(t, rest, adjusted, "200", "20", "5", "18", "0.00002", "0.0000002")

	publishWeighedTestComposition(t, store, product, weighedIngredientComposition(125000, 20000, false))
	expectPreparedNutrition(t, rest, adjusted, "200", "20", "5", "18", "0.00002", "0.0000002")
	expectWeighedBatchReports(t, rest, adjusted, "200", "20", "5", "18")
	server := httptest.NewServer(newMealMCPTransport(store, func(context.Context) string { return owner }, false, true, true, ""))
	t.Cleanup(server.Close)
	client, err := mealMCPClient(t.Context(), server.URL, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	args := map[string]any{"meal_id": created.ID, "revision": 2, "grams": 100, "idempotency_key": "weighed-explicit-refresh"}
	refreshed := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, preparedCorrectionTool, args))
	if refreshed.ID != created.ID || refreshed.Revision != 3 || refreshed.Grams != 100 ||
		refreshed.ProteinMg == nil || *refreshed.ProteinMg != 30000 {
		t.Fatalf("explicit MCP correction differs: %+v", refreshed)
	}
	expectPreparedNutrition(t, rest, refreshed, "225", "30", "5", "18", "0.00002", "0.0000002")
	expectWeighedBatchReports(t, rest, refreshed, "225", "30", "5", "18")

	createdAgain := decode[nutrition.Meal](t, request(rest, http.MethodPost, path, "weighed-create", createBody), http.StatusCreated)
	adjustedAgain := decode[nutrition.Meal](t, request(rest, http.MethodPatch, mealPath+"/prepared-portion", "weighed-adjust", adjustBody), http.StatusOK)
	refreshedAgain := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, client, preparedCorrectionTool, args))
	if !reflect.DeepEqual(createdAgain, created) || !reflect.DeepEqual(adjustedAgain, adjusted) || !reflect.DeepEqual(refreshedAgain, refreshed) {
		t.Fatal("retry changed an earlier meal receipt")
	}
	expectStockError(t, request(rest, http.MethodPatch, mealPath+"/prepared-portion", "weighed-adjust", `{"revision":1,"grams":101}`),
		http.StatusConflict, "operation_id_reused", "")
	stale := decode[apiError](t, request(rest, http.MethodPatch, mealPath+"/prepared-portion", "stale-adjust", adjustBody), http.StatusConflict)
	if stale.Code != "revision_conflict" || !reflect.DeepEqual(stale.Current, &refreshed) {
		t.Fatalf("revision conflict did not return the current meal: %+v", stale)
	}
	expectStockError(t, request(other, http.MethodGet, mealPath+"/prepared-nutrients", "", ""), http.StatusNotFound, "meal_not_found", "")
	expectUnauthorized(t, requestWithToken(rest, "", http.MethodGet, mealPath+"/prepared-nutrients", "", ""))
	expectPreparedBatchFraction(t, rest, batch.ID, 7, 8)
	for _, ingredient := range batch.Ingredients {
		expectStockBalance(t, rest, ingredient.LotID, 0)
	}
	history := decode[[]nutrition.Meal](t, request(rest, http.MethodGet, mealPath+"/revisions", "", ""), http.StatusOK)
	snapshot := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if !reflect.DeepEqual(history, []nutrition.Meal{created, adjusted, refreshed}) ||
		snapshot.Cursor != 3 || !reflect.DeepEqual(snapshot.Meals, []nutrition.Meal{refreshed}) {
		t.Fatalf("retries or rejections altered history: %+v, %+v", history, snapshot)
	}
}

func TestWeighedPreparedNutritionPreservesFractionWhenYieldIsUnknown(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	rest := NewHandler(store, testSessions{account: owner})
	batch, _ := weighedBatchFixture(t, store, rest, nil)
	path := preparedBatchesPath + "/" + batch.ID + "/portions"
	expectStockError(t, request(rest, http.MethodPost, path, "mixed-size",
		`{"date":"2026-11-24","grams":200,"basis":"whole","fraction":{"numerator":1,"denominator":4}}`),
		http.StatusBadRequest, "invalid_request", "body")
	expectStockError(t, request(rest, http.MethodPost, path, "unknown-weighed-portion", `{"date":"2026-11-24","grams":200}`),
		http.StatusConflict, "prepared_batch_yield_unknown", "")
	expectPreparedBatchFraction(t, rest, batch.ID, 1, 1)
	before := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if before.Cursor != 0 || len(before.Meals) != 0 {
		t.Fatalf("failed weighed request added a meal: %+v", before)
	}
	fraction := request(rest, http.MethodPost, path, "unknown-weighed-portion", preparedPortionBody("whole", 1, 4))
	meal := decode[nutrition.Meal](t, fraction, http.StatusCreated)
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(fraction.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	if _, present := wire["grams"]; present || meal.Grams != 0 {
		t.Fatalf("the unknown serving weight was filled: %s", fraction.Body)
	}
	expectPreparedNutrition(t, rest, meal, "400", "40", "10", "36", "0.00004", "0.0000004")
	expectWeighedBatchReports(t, rest, meal, "400", "40", "10", "36")
	expectStockError(t, request(rest, http.MethodPatch, "/v1/meals/"+meal.ID+"/prepared-portion", "unknown-weighed-adjust",
		`{"revision":1,"grams":100}`), http.StatusConflict, "prepared_batch_yield_unknown", "")
	final := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if final.Cursor != 1 || !reflect.DeepEqual(final.Meals, []nutrition.Meal{meal}) {
		t.Fatalf("failed correction altered the confirmed serving: %+v", final)
	}
	expectPreparedBatchFraction(t, rest, batch.ID, 3, 4)
}
