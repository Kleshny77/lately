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

	"lately/internal/nutrition"
)

const householdMealsPath = "/v1/meals/household"

const spoonMealBody = `{
	"name":" Арахисовая паста ", "date":"2026-11-24", "protein_mg_per_100g":12500,
	"household_portion": {
		"unit":"tablespoon", "quantity_min_milli":2000, "quantity_max_milli":2000, "source_text":" две столовые ложки ",
		"evidence":{"kind":"personal_measure","description":" Взвесил одну ложку этой пасты. ","mass_per_unit_milli_grams":{"min":12000,"max":15000}}
	}
}`

const pinchMealBody = `{
	"name":"Перец", "date":"2026-11-24",
	"household_portion":{"unit":"pinch","quantity_min_milli":1000,"quantity_max_milli":1000,"source_text":"щепотка"}
}`

func TestHouseholdMealHTTPSnapshotAndWeightCorrection(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodPost, householdMealsPath, "spoons", spoonMealBody))
	created := request(handler, http.MethodPost, householdMealsPath, "spoons", spoonMealBody)
	spoons := decode[nutrition.Meal](t, created, http.StatusCreated)
	path := "/v1/meals/" + spoons.ID
	if spoons.ID == "" || spoons.Name != "Арахисовая паста" || spoons.Date != "2026-11-24" || spoons.Revision != 1 || spoons.RecordedAt.IsZero() ||
		spoons.Grams != 0 || spoons.ProteinMg != nil || spoons.ProteinMgPer100g == nil || *spoons.ProteinMgPer100g != 12500 ||
		created.Header().Get("Location") != path || created.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected household entry: %+v, headers %v", spoons, created.Header())
	}
	portion := spoons.HouseholdPortion
	if portion == nil || portion.Unit != "tablespoon" || portion.SourceText != "две столовые ложки" || portion.QuantityMinMilli != 2000 || portion.QuantityMaxMilli != 2000 ||
		portion.MassStatus != "estimated" || portion.Evidence == nil || portion.Evidence.Kind != "personal_measure" ||
		portion.Evidence.Description != "Взвесил одну ложку этой пасты." || portion.Evidence.MassPerUnitMilliGrams != (nutrition.AmountRange{Min: 12000, Max: 15000}) ||
		!reflect.DeepEqual(portion.MassMilliGrams, &nutrition.AmountRange{Min: 24000, Max: 30000}) ||
		!reflect.DeepEqual(portion.EstimatedProteinMg, &nutrition.AmountRange{Min: 3000, Max: 3750}) {
		t.Fatalf("unexpected spoon measure: %s", created.Body)
	}
	fields := decode[map[string]json.RawMessage](t, created, http.StatusCreated)
	if _, hasGrams := fields["grams"]; hasGrams || string(fields["protein_mg"]) != "null" {
		t.Fatalf("estimated record returned exact values: %s", created.Body)
	}
	expectStockError(t, request(other, http.MethodGet, path, "", ""), http.StatusNotFound, "meal_not_found", "")
	if read := decode[nutrition.Meal](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK); !reflect.DeepEqual(read, spoons) {
		t.Fatalf("GET %+v, want %+v", read, spoons)
	}
	expectStockError(t, request(handler, http.MethodPost, householdMealsPath, "spoons", strings.Replace(spoonMealBody, "две столовые ложки", "мои две ложки", 1)),
		http.StatusConflict, "operation_id_reused", "")
	expectStockError(t, request(handler, http.MethodPost, "/v1/meals", "spoons", create), http.StatusConflict, "operation_id_reused", "")

	ordinary := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "ordinary", create), http.StatusCreated)
	pinch := decode[nutrition.Meal](t, request(handler, http.MethodPost, householdMealsPath, "pinch", pinchMealBody), http.StatusCreated)
	if pinch.Grams != 0 || pinch.ProteinMg != nil || pinch.HouseholdPortion == nil || pinch.HouseholdPortion.MassStatus != "unknown" ||
		pinch.HouseholdPortion.SourceText != "щепотка" || pinch.HouseholdPortion.EstimatedProteinMg != nil || pinch.HouseholdPortion.MassMilliGrams != nil || pinch.HouseholdPortion.Evidence != nil {
		t.Fatalf("unknown pinch mass was changed: %+v", pinch)
	}
	assertSummary := func(meals, knownMeals, known int64, estimate *nutrition.AmountRange) {
		t.Helper()
		summary := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK)
		if summary.MealCount != meals || summary.ProteinCount != knownMeals || summary.KnownProtein == nil || *summary.KnownProtein != known ||
			!reflect.DeepEqual(summary.EstimatedProteinMg, estimate) {
			t.Fatalf("unexpected combined summary: %+v", summary)
		}
	}
	assertSummary(3, 1, 7000, &nutrition.AmountRange{Min: 3000, Max: 3750})
	snapshot := decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, "/v1/sync/snapshot", "", ""), http.StatusOK)
	if snapshot.Cursor != 3 || len(snapshot.Meals) != 3 {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	wantMeals := map[string]nutrition.Meal{spoons.ID: spoons, ordinary.ID: ordinary, pinch.ID: pinch}
	for _, meal := range snapshot.Meals {
		if !reflect.DeepEqual(meal, wantMeals[meal.ID]) {
			t.Fatalf("snapshot meal differs: %+v", meal)
		}
	}

	readKey := syntheticMCPToken(mcpReadTokenPrefix)
	hash := sha256.Sum256([]byte(readKey))
	mcpServer := httptest.NewServer(NewMealMCPHandler(store, owner, &hash, nil))
	t.Cleanup(mcpServer.Close)
	mcpClient, err := mealMCPClient(t.Context(), mcpServer.URL, readKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mcpClient.Close() })
	read := callMCPTool(t, mcpClient, "get_meal", map[string]any{"meal_id": spoons.ID})
	wanted := decode[map[string]any](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if read.IsError || !reflect.DeepEqual(read.StructuredContent, wanted) {
		t.Fatalf("MCP household reading differs from REST: %+v, want %+v", read, wanted)
	}

	const weighBody = `{"grams":28,"revision":1}`
	weighed := decode[nutrition.Meal](t, request(handler, http.MethodPatch, path+"/portion", "weigh", weighBody), http.StatusOK)
	if weighed.ID != spoons.ID || weighed.Date != spoons.Date || !weighed.RecordedAt.Equal(spoons.RecordedAt) || weighed.Revision != 2 ||
		weighed.HouseholdPortion != nil || weighed.Grams != 28 || weighed.ProteinMg == nil || *weighed.ProteinMg != 3500 {
		t.Fatalf("weight correction lost entry identity or point protein: %+v", weighed)
	}
	if replay := decode[nutrition.Meal](t, request(handler, http.MethodPatch, path+"/portion", "weigh", weighBody), http.StatusOK); !reflect.DeepEqual(replay, weighed) {
		t.Fatalf("weight correction replay differs: %+v", replay)
	}
	canonicalReplay := strings.NewReplacer(" Арахисовая паста ", "Арахисовая паста", " две столовые ложки ", "две столовые ложки",
		" Взвесил одну ложку этой пасты. ", "Взвесил одну ложку этой пасты.").Replace(spoonMealBody)
	replayed := request(handler, http.MethodPost, householdMealsPath, "spoons", canonicalReplay)
	if saved := decode[nutrition.Meal](t, replayed, http.StatusCreated); !reflect.DeepEqual(saved, spoons) || replayed.Header().Get("Location") != path {
		t.Fatalf("create replay after correction differs: %+v, %v", saved, replayed.Header())
	}
	if history := decode[[]nutrition.Meal](t, request(handler, http.MethodGet, path+"/revisions", "", ""), http.StatusOK); !reflect.DeepEqual(history, []nutrition.Meal{spoons, weighed}) {
		t.Fatalf("unexpected revision history: %+v", history)
	}
	changes := decode[nutrition.SyncPage](t, request(handler, http.MethodGet, "/v1/sync/changes?after=0", "", ""), http.StatusOK)
	if changes.Cursor != 4 || changes.HasMore || len(changes.Changes) != 4 || !reflect.DeepEqual(changes.Changes[0].Meal, &spoons) || !reflect.DeepEqual(changes.Changes[3].Meal, &weighed) {
		t.Fatalf("unexpected change page: %+v", changes)
	}
	assertSummary(3, 2, 10500, nil)
	expectStatus(t, request(handler, http.MethodDelete, path+"?revision=2", "delete", ""), http.StatusNoContent)
	assertSummary(2, 1, 7000, nil)
}

func TestHouseholdMealHTTPValidationAndJSONLimits(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	expectStockError(t, request(handler, http.MethodPost, householdMealsPath, "", pinchMealBody), http.StatusBadRequest, "invalid_request", "Idempotency-Key")
	for _, test := range []struct{ body, field string }{
		{`null`, "body"},
		{pinchMealBody + " {}", "body"},
		{pinchMealBody + strings.Repeat(" ", householdMealBodyLimitBytes), "body"},
		{strings.Replace(pinchMealBody, `"date":`, `"grams":40,"date":`, 1), "body"},
		{`{"name":"Перец","date":"2026-11-24"}`, "household_portion"},
		{`{"name":"Перец","date":"2026-11-24","household_portion":null}`, "household_portion"},
		{strings.Replace(pinchMealBody, `"unit":"pinch"`, `"unit":123`, 1), "household_portion"},
		{strings.Replace(pinchMealBody, `"unit":"pinch"`, `"mystery":true,"unit":"pinch"`, 1), "household_portion"},
		{strings.Replace(pinchMealBody, `"unit":"pinch"`, `"unit":"bucket"`, 1), "household_portion"},
		{strings.Replace(pinchMealBody, `"quantity_min_milli":1000`, `"quantity_min_milli":1001`, 1), "household_portion"},
		{strings.Replace(spoonMealBody, `"kind":"personal_measure"`, `"kind":"guess"`, 1), "household_portion"},
		{strings.Replace(spoonMealBody, `"max":15000`, `"max":100000000`, 1), "household_portion"},
		{strings.Replace(pinchMealBody, "2026-11-24", "2026-02-30", 1), "date"},
		{strings.Replace(pinchMealBody, "Перец", " ", 1), "name"},
		{strings.Replace(spoonMealBody, "12500", "100001", 1), "protein_mg_per_100g"},
		{strings.Replace(pinchMealBody, `"date":`, `"composition_version_id":"bad-id","date":`, 1), "composition_version_id"},
	} {
		expectStockError(t, request(handler, http.MethodPost, householdMealsPath, "household", test.body), http.StatusBadRequest, "invalid_request", test.field)
	}
	maxUnicode := `\uD83D\uDCA1`
	body := fmt.Sprintf(`{"name":"%s","date":"2026-11-24","household_portion":{"unit":"cube","quantity_min_milli":1000,"quantity_max_milli":1000,"source_text":"%s","evidence":{"kind":"packaging","description":"%s","mass_per_unit_milli_grams":{"min":4250,"max":4250}}}}`,
		strings.Repeat(maxUnicode, 160), strings.Repeat(maxUnicode, 500), strings.Repeat(maxUnicode, 300))
	if len(body) <= 4096 || len(body) >= householdMealBodyLimitBytes {
		t.Fatalf("escaped Unicode fixture length = %d", len(body))
	}
	meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, householdMealsPath, "household", body), http.StatusCreated)
	if meal.HouseholdPortion == nil || meal.HouseholdPortion.MassStatus != "estimated" || meal.HouseholdPortion.Evidence == nil ||
		meal.HouseholdPortion.Evidence.Kind != "packaging" || !reflect.DeepEqual(meal.HouseholdPortion.MassMilliGrams, &nutrition.AmountRange{Min: 4250, Max: 4250}) ||
		meal.Grams != 0 || meal.HouseholdPortion.EstimatedProteinMg != nil {
		t.Fatalf("packaging estimate differs: %+v", meal)
	}
}

func TestHouseholdMealHTTPFractionalMeasureAndComposition(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	product, err := store.CreateProduct(t.Context(), owner, "Тестовая смесь")
	if err != nil {
		t.Fatal(err)
	}
	recordComposition := func(basisMilli int64, basisUnit string) string {
		t.Helper()
		version, err := store.RecordProductComposition(t.Context(), owner, product.ID, nutrition.ProductCompositionInput{
			SourceURL: "https://example.test/ticket/sample",
			Nutrients: []nutrition.ProductNutrientInput{{
				NutrientCode: "protein", AmountMilli: new(int64(12500)), Unit: "g", BasisMilli: basisMilli, BasisUnit: basisUnit,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return version.ID
	}
	compatible := recordComposition(100000, "g")
	incompatible := recordComposition(1000, "piece")
	const base = `{"name":"Тестовая смесь","date":"2026-11-24","household_portion":{"unit":"pinch","quantity_min_milli":1500,"quantity_max_milli":1700,"source_text":"полторы щепотки","evidence":{"kind":"reference","description":"Из моей таблицы мер","mass_per_unit_milli_grams":{"min":333,"max":334}}}}`
	withComposition := func(version string) string {
		return strings.Replace(base, `"date":`, fmt.Sprintf(`"composition_version_id":%q,"date":`, version), 1)
	}
	for _, test := range []struct {
		key, body string
		protein   *nutrition.AmountRange
	}{
		{"rounded", withComposition(strings.ToUpper(compatible)), &nutrition.AmountRange{Min: 62, Max: 71}},
		{"incompatible", withComposition(incompatible), nil},
		{"known-zero", strings.Replace(base, `"date":`, `"protein_mg_per_100g":0,"date":`, 1), &nutrition.AmountRange{Min: 0, Max: 0}},
	} {
		meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, householdMealsPath, test.key, test.body), http.StatusCreated)
		if meal.HouseholdPortion == nil || !reflect.DeepEqual(meal.HouseholdPortion.MassMilliGrams, &nutrition.AmountRange{Min: 499, Max: 568}) ||
			!reflect.DeepEqual(meal.HouseholdPortion.EstimatedProteinMg, test.protein) || meal.ProteinMg != nil {
			t.Fatalf("%s returned unexpected estimate: %+v", test.key, meal.HouseholdPortion)
		}
	}
	expectStockError(t, request(handler, http.MethodPost, householdMealsPath, "missing-version", withComposition("ac287016-4f2b-4b15-8b44-80394af36c33")),
		http.StatusNotFound, "composition_version_not_found", "")
	conflicting := strings.Replace(withComposition(compatible), `"date":`, `"protein_mg_per_100g":0,"date":`, 1)
	expectStockError(t, request(handler, http.MethodPost, householdMealsPath, "conflicting-protein", conflicting), http.StatusBadRequest, "invalid_request", "protein_mg_per_100g")
}
