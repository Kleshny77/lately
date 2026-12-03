package httpapi

import (
	"encoding/csv"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"lately/internal/nutrition"
)

const mealExportPath = "/v1/meals/export.csv"

func TestMealExportRejectsUnauthorizedAndInvalidPeriods(t *testing.T) {
	handler := NewHandler(nil, testSessions{account: owner})
	valid := mealExportPath + "?from=2024-04-04&to=2024-04-10"
	expectStatus(t, requestWithToken(handler, "", http.MethodGet, valid, "", ""), http.StatusUnauthorized)
	expectStatus(t, requestWithToken(handler, "other-token", http.MethodGet, valid, "", ""), http.StatusUnauthorized)

	for _, test := range []struct{ query, field string }{
		{"?to=2024-04-10", "from"},
		{"?from=2024-04-04", "to"},
		{"?from=2024-04-04&from=2024-04-04&to=2024-04-10", "from"},
		{"?from=2024-04-04&to=2024-04-08&to=2024-04-10", "to"},
		{"?from=2024-04-4&to=2024-04-10", "from"},
		{"?from=2024-02-30&to=2024-04-10", "from"},
		{"?from=0000-04-04&to=0000-04-10", "from"},
		{"?from=2024-04-04&to=2024-04-03", "to"},
		{"?from=2024-04-04&to=2024-04-11", "to"},
		{"?from=2024-04-04&to=2024-04-10&account_id=other-account", "query"},
		{"?from=2024-04-04&to=2024-04-10&broken=%GG", "query"},
	} {
		t.Run(test.query, func(t *testing.T) {
			answer := decode[apiError](t, request(handler, http.MethodGet, mealExportPath+test.query, "", ""), http.StatusBadRequest)
			if answer.Code != "invalid_request" || answer.Field != test.field {
				t.Fatalf("error = %+v, want invalid_request for %s", answer, test.field)
			}
		})
	}
}

func TestMealExportKeepsOwnerPortionsTimesAndPinnedNutrients(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	product, err := store.CreateProduct(t.Context(), owner, "Тестовый йогурт")
	if err != nil {
		t.Fatal(err)
	}
	saveComposition := func(nutrients ...nutrition.ProductNutrientInput) string {
		t.Helper()
		version, err := store.RecordProductComposition(t.Context(), owner, product.ID, nutrition.ProductCompositionInput{
			SourceURL: "https://example.test/label", Nutrients: nutrients,
		})
		if err != nil {
			t.Fatal(err)
		}
		return version.ID
	}
	firstVersion := saveComposition(
		nutrition.ProductNutrientInput{NutrientCode: "protein", Unit: "g", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(12000))},
		nutrition.ProductNutrientInput{NutrientCode: "energy", Unit: "kj", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(627600))},
		nutrition.ProductNutrientInput{NutrientCode: "fat", Unit: "mg", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(0))},
		nutrition.ProductNutrientInput{NutrientCode: "carbohydrate", Unit: "ug", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(17_000_000_000))},
	)
	add := func(handler http.Handler, operation, body string) nutrition.Meal {
		t.Helper()
		return decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", operation, body), http.StatusCreated)
	}
	pinned := add(handler, "pinned-meal", fmt.Sprintf(`{
		"name":"Йогурт, \"тестовый\"\nбез добавок", "date":"2024-04-04", "grams":150,
		"consumed_at":"2024-04-04T01:00:00.123456+03:00", "composition_version_id":%q
	}`, firstVersion))
	if pinned.ProductID != nil {
		t.Fatalf("fixture should have a pinned version without the meal product ID: %+v", pinned)
	}
	newVersion := saveComposition(
		nutrition.ProductNutrientInput{NutrientCode: "protein", Unit: "g", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(8250))},
		nutrition.ProductNutrientInput{NutrientCode: "energy", Unit: "kcal", BasisUnit: "g", BasisMilli: 13, AmountMilli: new(int64(math.MaxInt64))},
		nutrition.ProductNutrientInput{NutrientCode: "fat", Unit: "g", BasisUnit: "ml", BasisMilli: 100000, AmountMilli: new(int64(8000))},
		nutrition.ProductNutrientInput{NutrientCode: "carbohydrate", Unit: "g", BasisUnit: "g", BasisMilli: 100000, Range: &nutrition.ProductNutrientRange{MinMilli: 500, MaxMilli: 2000}},
	)
	corrected := decode[nutrition.Meal](t, request(handler, http.MethodPatch, "/v1/meals/"+pinned.ID+"/portion", "correct-portion", `{"revision":1,"grams":125}`), http.StatusOK)
	partial := add(handler, "partial-meal", fmt.Sprintf(`{"name":"＠условная мера","date":"2024-04-05","grams":80,"composition_version_id":%q}`, newVersion))
	spoons := decode[nutrition.Meal](t, request(handler, http.MethodPost, householdMealsPath, "spoon-meal", `{
		"name":"Паста", "date":"2024-04-10", "protein_mg_per_100g":12500,
		"household_portion":{"unit":"tablespoon","quantity_min_milli":1500,"quantity_max_milli":2000,"source_text":"@ 1,5–2 ложки",
		"evidence":{"kind":"personal_measure","description":"Тест","mass_per_unit_milli_grams":{"min":12000,"max":15000}}}
	}`), http.StatusCreated)
	batch := preparedPortionFixture(t, store, handler, new(400))
	prepared := decode[nutrition.Meal](t, request(handler, http.MethodPost, preparedBatchesPath+"/"+batch.ID+"/portions", "prepared-meal",
		strings.Replace(preparedPortionBody("whole", 1, 5), "2026-11-24", "2024-04-10", 1)), http.StatusCreated)
	deleted := add(handler, "hide", `{"name":"Удалённая запись","date":"2024-04-06","grams":40}`)
	expectStatus(t, request(handler, http.MethodDelete, "/v1/meals/"+deleted.ID+"?revision=1", "delete-meal", ""), http.StatusNoContent)
	add(handler, "before", `{"name":"За пределами недели","date":"2024-04-03","grams":40}`)
	add(handler, "after", `{"name":"За пределами недели","date":"2024-04-11","grams":40}`)
	foreign := add(other, "different-owner", `{"name":"Чужая запись","date":"2024-04-10","grams":30}`)
	before, err := store.Snapshot(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}

	path := mealExportPath + "?from=2024-04-04&to=2024-04-10"
	response := request(handler, http.MethodGet, path, "", "")
	rows := parseMealExportCSV(t, response)
	if got := response.Header().Get("Content-Disposition"); got != `attachment; filename="lately-meals-2024-04-04-2024-04-10.csv"` {
		t.Fatalf("download filename = %q", got)
	}
	expected := [][]string{
		{"meal_id", "date", "recorded_at_utc", "consumed_at_utc", "name", "portion_grams", "portion_unit", "portion_quantity_min", "portion_quantity_max", "portion_source_text", "prepared_fraction_numerator", "prepared_fraction_denominator", "energy_kcal", "protein_g", "protein_estimate_min_g", "protein_estimate_max_g", "fat_g", "carbohydrate_g"},
		{pinned.ID, "2024-04-04", pinned.RecordedAt.Format(time.RFC3339Nano), "2024-04-03T22:00:00.123456Z", pinned.Name, "125", "", "", "", "", "", "", "187.5", "15", "", "", "0", "21.25"},
		{partial.ID, "2024-04-05", partial.RecordedAt.Format(time.RFC3339Nano), "", "'＠условная мера", "80", "", "", "", "", "", "", "56759212534490928043.076923", "6.6", "", "", "", ""},
		{spoons.ID, "2024-04-10", spoons.RecordedAt.Format(time.RFC3339Nano), "", spoons.Name, "", "tablespoon", "1.5", "2", "'@ 1,5–2 ложки", "", "", "", "", "2.25", "3.75", "", ""},
		{prepared.ID, "2024-04-10", prepared.RecordedAt.Format(time.RFC3339Nano), "", prepared.Name, "80", "", "", "", "", "1", "5", "", "3.5", "", "", "", ""},
	}
	if !slices.EqualFunc(rows, expected, slices.Equal[[]string]) {
		t.Fatalf("owner export rows = %q, want %q", rows, expected)
	}
	otherRows := parseMealExportCSV(t, request(other, http.MethodGet, path, "", ""))
	if len(otherRows) != 2 || !slices.Equal(otherRows[0], expected[0]) || otherRows[1][0] != foreign.ID || otherRows[1][13] != "" {
		t.Fatalf("other export rows = %q", otherRows)
	}
	empty := parseMealExportCSV(t, request(handler, http.MethodGet, mealExportPath+"?from=2024-04-01&to=2024-04-01", "", ""))
	if len(empty) != 1 || !slices.Equal(empty[0], expected[0]) {
		t.Fatalf("empty export rows = %q", empty)
	}
	after, err := store.Snapshot(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	if before.Cursor != after.Cursor || corrected.RecordedAt != pinned.RecordedAt || corrected.Revision != 2 {
		t.Fatalf("export or correction changed stored history unexpectedly: cursors %d and %d, corrected %+v", before.Cursor, after.Cursor, corrected)
	}
}

func parseMealExportCSV(t *testing.T, response *httptest.ResponseRecorder) [][]string {
	t.Helper()
	expectStatus(t, response, http.StatusOK)
	if response.Header().Get("Content-Type") != "text/csv; charset=utf-8" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("response headers = %v", response.Header())
	}
	rows, err := csv.NewReader(response.Body).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestSpreadsheetMealTextPrefixesFormulaLikeText(t *testing.T) {
	for _, text := range []string{"=текст", "+текст", "-текст", "@текст", "\u00a0 ＝текст", "\ufeff＋текст", "\tстрока", " \rстрока", "\nстрока"} {
		if got := spreadsheetMealText(text); got != "'"+text {
			t.Errorf("spreadsheet text = %q, want apostrophe before %q", got, text)
		}
	}
	for _, text := range []string{"каша, \"овсяная\"\nмолоко", "", "\u00a0еда"} {
		if got := spreadsheetMealText(text); got != text {
			t.Errorf("spreadsheet text = %q, want original %q", got, text)
		}
	}
}
