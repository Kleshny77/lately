package httpapi

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"lately/internal/nutrition"
)

const confirmationBody = `{
	"source_url":"https://example.test/verified-label",
	"nutrients":[
		{"nutrient_code":"protein","unit":"g","basis_milli":100000,"basis_unit":"g","amount_milli":12000},
		{"nutrient_code":"fiber","unit":"g","basis_milli":100000,"basis_unit":"g","range_milli":{"min":0,"max":1200}}
	]
}`

func TestMealProteinEstimateBecomesConfirmedOnTheSameDay(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	foreign := NewHandler(store, testSessions{account: "other-account"})
	product := decode[nutrition.Product](t, request(handler, http.MethodPost, "/v1/products", "",
		`{"name":"Тестовая смесь"}`), http.StatusCreated)
	const estimateSource = "https://example.test/analog"
	body := fmt.Sprintf(`{"name":"Тестовая смесь","date":"2026-11-24","grams":150,"product_id":%q,
		"protein_estimate":{"protein_mg_per_100g":8000,"source_url":%q}}`, strings.ToUpper(product.ID), estimateSource)
	meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "estimate-measured", body), http.StatusCreated)
	if meal.ProductID == nil || *meal.ProductID != product.ID || meal.ProteinEstimate == nil || meal.ProteinEstimate.SourceURL != estimateSource ||
		meal.ProteinEstimate.ProteinMgPer100g == nil || *meal.ProteinEstimate.ProteinMgPer100g != 8000 ||
		meal.ProteinMg != nil || !reflect.DeepEqual(meal.EstimatedProteinMg, &nutrition.AmountRange{Min: 12000, Max: 12000}) {
		t.Fatalf("unexpected initial measured meal: %+v", meal)
	}
	expectStockError(t, request(foreign, http.MethodPost, "/v1/meals", "estimate-measured", body),
		http.StatusNotFound, "product_not_found", "")
	householdBody := fmt.Sprintf(`{"name":"Тестовая смесь","date":"2026-11-24","product_id":%q,
		"protein_estimate":{"protein_mg_per_100g":8000,"source_url":%q},
		"household_portion":{"unit":"tablespoon","quantity_min_milli":2000,"quantity_max_milli":2000,"source_text":"две ложки",
		"evidence":{"kind":"personal_measure","description":"Взвесил одну ложку","mass_per_unit_milli_grams":{"min":10000,"max":15000}}}}`,
		strings.ToUpper(product.ID), estimateSource)
	household := decode[nutrition.Meal](t,
		request(handler, http.MethodPost, householdMealsPath, "estimate-household", householdBody), http.StatusCreated)
	if household.ProductID == nil || *household.ProductID != product.ID || household.ProteinEstimate == nil ||
		household.EstimatedProteinMg != nil || household.HouseholdPortion == nil ||
		!reflect.DeepEqual(household.HouseholdPortion.EstimatedProteinMg, &nutrition.AmountRange{Min: 1600, Max: 2400}) {
		t.Fatalf("unexpected initial household meal: %+v", household)
	}
	decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "manual-known", create), http.StatusCreated)
	assertDay := func(known, knownMeals int64, estimate, total nutrition.AmountRange) {
		t.Helper()
		got := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK)
		if got.MealCount != 3 || got.ProteinCount != knownMeals || got.KnownProtein == nil || *got.KnownProtein != known ||
			!reflect.DeepEqual(got.EstimatedProteinMg, &estimate) || !reflect.DeepEqual(got.TotalProteinMg, &total) {
			t.Fatalf("day = %+v, want known=%d estimated=%+v total=%+v", got, known, estimate, total)
		}
	}
	assertDay(7000, 1, nutrition.AmountRange{Min: 13600, Max: 14400}, nutrition.AmountRange{Min: 20600, Max: 21400})
	path := "/v1/meals/" + meal.ID
	corrected := decode[nutrition.Meal](t, request(handler, http.MethodPatch, path+"/portion", "correct-estimate",
		`{"revision":1,"grams":125}`), http.StatusOK)
	if corrected.Revision != 2 || corrected.ID != meal.ID || corrected.ProteinMg != nil ||
		!reflect.DeepEqual(corrected.EstimatedProteinMg, &nutrition.AmountRange{Min: 10000, Max: 10000}) {
		t.Fatalf("weight correction did not recompute estimate: %+v", corrected)
	}
	assertDay(7000, 1, nutrition.AmountRange{Min: 11600, Max: 12400}, nutrition.AmountRange{Min: 18600, Max: 19400})
	discarded := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "estimate-discarded", body), http.StatusCreated)
	discardedPath := "/v1/meals/" + discarded.ID
	expectStatus(t, request(handler, http.MethodDelete, discardedPath+"?revision=1", "discard-estimate", ""), http.StatusNoContent)
	before := decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, snapshotPath, "", ""), http.StatusOK)

	confirmPath := "/v1/products/" + strings.ToUpper(product.ID) + "/composition-versions"
	expectStockError(t, request(foreign, http.MethodPost, confirmPath, "confirm-label", confirmationBody),
		http.StatusNotFound, "product_not_found", "")
	response := request(handler, http.MethodPost, confirmPath, "confirm-label", confirmationBody)
	version := decode[productCompositionResponse](t, response, http.StatusCreated)
	versionPath := "/v1/products/" + product.ID + "/composition-versions/" + version.ID
	if version.ProductID != product.ID || version.ID == "" || version.RecordedAt.IsZero() ||
		version.SourceURL != "https://example.test/verified-label" || response.Header().Get("Location") != versionPath ||
		len(version.Nutrients) != 2 || version.Nutrients[0].Code != "fiber" ||
		!reflect.DeepEqual(version.Nutrients[0].RangeMilli, &nutrition.AmountRange{Min: 0, Max: 1200}) ||
		version.Nutrients[1].Code != "protein" || version.Nutrients[1].AmountMilli == nil || *version.Nutrients[1].AmountMilli != 12000 {
		t.Fatalf("invalid composition: %+v, headers %v", version, response.Header())
	}
	if got := decode[productCompositionResponse](t, request(handler, http.MethodGet, versionPath, "", ""), http.StatusOK); !reflect.DeepEqual(got, version) {
		t.Fatalf("GET returned a different composition: %+v", got)
	}
	expectStockError(t, request(handler, http.MethodGet, discardedPath, "", ""), http.StatusNotFound, "meal_not_found", "")
	expectStockError(t, request(foreign, http.MethodGet, versionPath, "", ""), http.StatusNotFound, "composition_version_not_found", "")
	updated := decode[nutrition.Meal](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if updated.ID != meal.ID || !updated.RecordedAt.Equal(meal.RecordedAt) || updated.Date != meal.Date || updated.Revision != 3 ||
		updated.Grams != 125 || updated.ProteinEstimate != nil || updated.EstimatedProteinMg != nil || updated.ProteinMg == nil || *updated.ProteinMg != 15000 ||
		updated.CompositionVersionID == nil || *updated.CompositionVersionID != version.ID {
		t.Fatalf("composition was not applied to the same meal: %+v", updated)
	}
	updatedHousehold := decode[nutrition.Meal](t, request(handler, http.MethodGet, "/v1/meals/"+household.ID, "", ""), http.StatusOK)
	if updatedHousehold.ID != household.ID || !updatedHousehold.RecordedAt.Equal(household.RecordedAt) || updatedHousehold.Date != household.Date ||
		updatedHousehold.Revision != 2 || updatedHousehold.ProteinEstimate != nil || updatedHousehold.ProteinMg != nil ||
		updatedHousehold.CompositionVersionID == nil || *updatedHousehold.CompositionVersionID != version.ID ||
		updatedHousehold.ProteinMgPer100g == nil || *updatedHousehold.ProteinMgPer100g != 12000 || updatedHousehold.HouseholdPortion == nil ||
		!reflect.DeepEqual(updatedHousehold.HouseholdPortion.EstimatedProteinMg, &nutrition.AmountRange{Min: 2400, Max: 3600}) {
		t.Fatalf("composition did not recompute the household entry: %+v", updatedHousehold)
	}
	assertDay(22000, 2, nutrition.AmountRange{Min: 2400, Max: 3600}, nutrition.AmountRange{Min: 24400, Max: 25600})
	history := decode[[]nutrition.Meal](t, request(handler, http.MethodGet, path+"/revisions", "", ""), http.StatusOK)
	if !reflect.DeepEqual(history, []nutrition.Meal{meal, corrected, updated}) {
		t.Fatalf("unexpected history %+v", history)
	}
	page := decode[nutrition.SyncPage](t, request(handler, http.MethodGet, fmt.Sprintf("%s?after=%d", changesPath, before.Cursor), "", ""), http.StatusOK)
	if page.Cursor != before.Cursor+2 || page.HasMore || len(page.Changes) != 2 {
		t.Fatalf("unexpected sync page: %+v", page)
	}
	wantSync := map[string]nutrition.Meal{updated.ID: updated, updatedHousehold.ID: updatedHousehold}
	for _, change := range page.Changes {
		expected, exists := wantSync[change.MealID]
		if !exists || change.Kind != "upsert" || change.Meal == nil || !reflect.DeepEqual(*change.Meal, expected) {
			t.Fatalf("invalid sync update: %+v", change)
		}
		delete(wantSync, change.MealID)
	}
	replay := request(handler, http.MethodPost, confirmPath, "confirm-label", confirmationBody)
	if got := decode[productCompositionResponse](t, replay, http.StatusCreated); !reflect.DeepEqual(got, version) ||
		replay.Header().Get("Location") != versionPath {
		t.Fatalf("replay changed composition: %+v", got)
	}
	expectStockError(t, request(handler, http.MethodPost, confirmPath, "confirm-label", strings.Replace(confirmationBody, "12000", "13000", 1)),
		http.StatusConflict, "operation_id_reused", "")
	afterReplay := decode[nutrition.SyncPage](t, request(handler, http.MethodGet, fmt.Sprintf("%s?after=%d", changesPath, page.Cursor), "", ""), http.StatusOK)
	if afterReplay.Cursor != page.Cursor || len(afterReplay.Changes) != 0 {
		t.Fatalf("composition replay created sync changes: %+v", afterReplay)
	}
}

func TestConfirmProductCompositionHTTPValidation(t *testing.T) {
	handler := NewHandler(nil, testSessions{account: owner})
	const path = "/v1/products/9d625080-e84a-4d42-9233-39e75da43b90/composition-versions"
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodPost, path, "op", confirmationBody))
	expectStockError(t, request(handler, http.MethodPost, path, "", confirmationBody), http.StatusBadRequest, "invalid_request", "Idempotency-Key")
	expectStockError(t, request(handler, http.MethodPost, "/v1/products/nope/composition-versions", "op", confirmationBody),
		http.StatusNotFound, "product_not_found", "")
	for _, test := range []struct{ name, body, field string }{
		{"null", `null`, "body"},
		{"trailing", confirmationBody + " {}", "body"},
		{"oversize", confirmationBody + strings.Repeat(" ", maxProductCompositionJSONBytes), "body"},
		{"unknown field", strings.Replace(confirmationBody, `"unit":"g"`, `"unit":"g","invalid":true`, 1), "body"},
		{"unknown range field", strings.Replace(confirmationBody, `"max":1200`, `"max":1200,"source":"unknown"`, 1), "body"},
		{"missing range endpoint", strings.Replace(confirmationBody, `"min":0,`, "", 1), "composition"},
	} {
		t.Run(test.name, func(t *testing.T) {
			expectStockError(t, request(handler, http.MethodPost, path, "validation", test.body), http.StatusBadRequest, "invalid_request", test.field)
		})
	}
}

func TestMealProteinEstimationAndCompositionRejectInvalidInputs(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	product := decode[nutrition.Product](t, request(handler, http.MethodPost, "/v1/products", "",
		`{"name":"Тестовый продукт"}`), http.StatusCreated)
	path := "/v1/products/" + product.ID + "/composition-versions"
	for _, test := range []struct{ name, body string }{
		{"duplicate nutrient", strings.Replace(confirmationBody, `"fiber"`, `"protein"`, 1)},
		{"bad source URL", strings.Replace(confirmationBody, "https://example.test/verified-label", "relative", 1)},
		{"point and range", strings.Replace(confirmationBody, `"range_milli":`, `"amount_milli":0,"range_milli":`, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			expectStockError(t, request(handler, http.MethodPost, path, "verify", test.body), http.StatusBadRequest, "invalid_request", "composition")
		})
	}
	const base = `{"name":"Тестовый продукт","date":"2026-11-24","grams":40`
	const estimate = `,"protein_estimate":{"protein_mg_per_100g":0,"source_url":"https://example.test/analog"}`
	for _, test := range []struct{ name, body, field string }{
		{"missing product", base + estimate + "}", "protein_estimate"},
		{"invalid product ID", base + `,"product_id":"bad"}`, "product_id"},
		{"manual and product", base + fmt.Sprintf(`,"product_id":%q,"protein_mg_per_100g":0}`, product.ID), "product_id"},
		{"unknown estimate field", base + fmt.Sprintf(`,"product_id":%q,"protein_estimate":{"foo":true}}`, product.ID), "body"},
		{"estimate without density", base + fmt.Sprintf(`,"product_id":%q,"protein_estimate":{"source_url":"https://example.test/analog"}}`, product.ID), "protein_estimate"},
	} {
		t.Run(test.name, func(t *testing.T) {
			expectStockError(t, request(handler, http.MethodPost, "/v1/meals", "estimate-invalid", test.body),
				http.StatusBadRequest, "invalid_request", test.field)
		})
	}
	t.Run("zero estimate with a long escaped source", func(t *testing.T) {
		source := "https://example.test/" + strings.Repeat(`\uD83D\uDCA1`, 2000)
		body := base + fmt.Sprintf(`,"product_id":%q,"protein_estimate":{"protein_mg_per_100g":0,"source_url":"%s"}}`, product.ID, source)
		if len(body) <= 16*1024 || len(body) >= mealBodyLimitBytes {
			t.Fatalf("escaped URL length = %d", len(body))
		}
		meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "zero-estimate", body), http.StatusCreated)
		if meal.ProteinMg != nil || !reflect.DeepEqual(meal.EstimatedProteinMg, &nutrition.AmountRange{}) {
			t.Fatalf("zero estimate was not preserved: %+v", meal)
		}
		summary := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK)
		if summary.KnownProtein != nil || !reflect.DeepEqual(summary.TotalProteinMg, &nutrition.AmountRange{}) {
			t.Fatalf("zero estimate did not appear in the daily total: %+v", summary)
		}
	})
}
