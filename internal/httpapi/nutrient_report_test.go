package httpapi

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"lately/internal/nutrition"
)

const nutrientReportTestPath = "/v1/nutrition/report/"

type nutrientReportAmountResponse struct {
	Code            string `json:"nutrient_code"`
	KnownAmountG    string `json:"known_amount_g"`
	MealsWithAmount int64  `json:"meals_with_amount"`
}

type nutrientReportDayResponse struct {
	nutritionWeekDayResponse
	Nutrients []nutrientReportAmountResponse `json:"nutrients"`
}

type nutrientReportResponse struct {
	From string                      `json:"from"`
	To   string                      `json:"to"`
	Days []nutrientReportDayResponse `json:"days"`
}

func TestNutrientReportRequiresSessionAndStrictPeriod(t *testing.T) {
	handler := NewHandler(nil, testSessions{account: owner})
	const validEnd = "2024-03-03"
	for _, accessToken := range []string{"", "invalid-token"} {
		response := requestWithToken(handler, accessToken, http.MethodGet,
			nutrientReportTestPath+validEnd+"?days=7", "", "")
		expectUnauthorized(t, response)
		if got := response.Header().Get(nutrientReportCacheHeader); got != "" {
			t.Fatalf("unauthorized report response had cache status %q", got)
		}
	}
	for _, test := range []struct{ suffix, field string }{
		{validEnd, "days"},
		{validEnd + "?days=", "days"},
		{validEnd + "?days=8", "days"},
		{validEnd + "?days=0", "days"},
		{validEnd + "?days=07", "days"},
		{validEnd + "?days=%2B7", "days"},
		{validEnd + "?days=7&days=7", "days"},
		{validEnd + "?days=7&account_id=other-account", "days"},
		{validEnd + "?days=%zz", "days"},
		{"2024-02-30?days=7", "date"},
		{"2024-2-29?days=7", "date"},
		{"0001-01-06?days=7", "date"},
		{"0001-01-29?days=30", "date"},
		{"10000-01-01?days=30", "date"},
	} {
		t.Run(test.suffix, func(t *testing.T) {
			response := request(handler, http.MethodGet, nutrientReportTestPath+test.suffix, "", "")
			got := decode[apiError](t, response, http.StatusBadRequest)
			if got.Code != "invalid_request" || got.Field != test.field || response.Header().Get("Cache-Control") != "no-store" ||
				response.Header().Get(nutrientReportCacheHeader) != "" {
				t.Fatalf("incorrect report error: %+v %v", got, response.Header())
			}
		})
	}
}

func TestNutrientReportCacheTracksMealChanges(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	first := NewHandler(store, testSessions{account: owner})
	second := NewHandler(store, testSessions{account: "other-account"})
	const reportDay = "2024-02-29"
	product := decode[nutrition.Product](t, request(first, http.MethodPost, "/v1/products", "",
		`{"name":"Тестовая смесь"}`), http.StatusCreated)
	meal := decode[nutrition.Meal](t, request(first, http.MethodPost, "/v1/meals", "cache-estimate", fmt.Sprintf(`{
		"name":"Тестовая смесь","date":%q,"grams":150,"product_id":%q,
		"protein_estimate":{"protein_mg_per_100g":8000,"source_url":"https://example.test/estimate"}
	}`, reportDay, product.ID)), http.StatusCreated)
	expectStatus(t, request(second, http.MethodPost, "/v1/meals", "cache-foreign", fmt.Sprintf(`{
		"name":"Тестовый приём","date":%q,"grams":200,"protein_mg_per_100g":7000
	}`, reportDay)), http.StatusCreated)

	read := func(client http.Handler, end string, days int, cache string) nutrientReportResponse {
		t.Helper()
		path := fmt.Sprintf("%s%s?days=%d", nutrientReportTestPath, end, days)
		response := request(client, http.MethodGet, path, "", "")
		got := decode[nutrientReportResponse](t, response, http.StatusOK)
		if got.To != end || len(got.Days) != days {
			t.Fatalf("wrong report window for %s: %+v", path, got)
		}
		if headers := response.Header(); headers.Get(nutrientReportCacheHeader) != cache ||
			headers.Get("Cache-Control") != "no-store" || headers.Get("Content-Type") != "application/json" {
			t.Fatalf("wrong headers for %s with cache %s: %v", path, cache, headers)
		}
		return got
	}
	initial := read(first, reportDay, 7, "miss")
	estimate := initial.Days[6]
	if estimate.MealCount != 1 || string(estimate.KnownProteinMg) != "null" ||
		!reflect.DeepEqual(estimate.EstimatedProteinMg, &nutrition.AmountRange{Min: 12000, Max: 12000}) {
		t.Fatalf("wrong initial estimate: %+v", estimate)
	}
	if hit := read(first, reportDay, 7, "hit"); !reflect.DeepEqual(initial, hit) {
		t.Fatalf("cached report differs from initial result: %+v", hit)
	}
	read(first, reportDay, 30, "miss")
	read(first, reportDay, 30, "hit")
	read(first, "2024-03-01", 7, "miss")
	read(first, "2024-03-01", 7, "hit")
	// Each owner has one recorded meal, so the cache must distinguish the accounts independently of the cursor.
	foreign := read(second, reportDay, 7, "miss").Days[6]
	if foreign.MealCount != 1 || string(foreign.KnownProteinMg) != "14000" || foreign.EstimatedProteinMg != nil {
		t.Fatalf("wrong second account report: %+v", foreign)
	}

	patch := func() {
		t.Helper()
		expectStatus(t, request(first, http.MethodPatch, "/v1/meals/"+meal.ID+"/portion", "cache-edit",
			`{"revision":1,"grams":125}`), http.StatusOK)
	}
	patch()
	edited := read(first, reportDay, 7, "miss")
	if got := edited.Days[6].EstimatedProteinMg; !reflect.DeepEqual(got, &nutrition.AmountRange{Min: 10000, Max: 10000}) {
		t.Fatalf("estimate after changing grams = %+v, want 10000 mg", got)
	}
	read(first, reportDay, 30, "miss")
	read(second, reportDay, 7, "hit")
	patch()
	if hit := read(first, reportDay, 7, "hit"); !reflect.DeepEqual(edited, hit) {
		t.Fatalf("replaying the edit changed the cached report: %+v", hit)
	}

	const confirmedComposition = `{
		"source_url":"https://example.test/verified-label",
		"nutrients":[
			{"nutrient_code":"protein","unit":"g","basis_milli":100000,"basis_unit":"g","amount_milli":12000},
			{"nutrient_code":"fiber","unit":"g","basis_milli":100000,"basis_unit":"g","amount_milli":4000}
		]
	}`
	expectStatus(t, request(first, http.MethodPost, "/v1/products/"+product.ID+"/composition-versions", "cache-confirm-label",
		confirmedComposition), http.StatusCreated)
	confirmed := read(first, reportDay, 7, "miss").Days[6]
	if string(confirmed.KnownProteinMg) != "15000" || confirmed.EstimatedProteinMg != nil ||
		!slices.Equal(confirmed.Nutrients, []nutrientReportAmountResponse{{"fiber", "5", 1}}) {
		t.Fatalf("confirmed composition not reflected in the report: %+v", confirmed)
	}
	read(first, reportDay, 7, "hit")

	expectStatus(t, request(first, http.MethodDelete, "/v1/meals/"+meal.ID+"?revision=3", "cache-delete", ""), http.StatusNoContent)
	deleted := read(first, reportDay, 7, "miss").Days[6]
	if deleted.MealCount != 0 || string(deleted.KnownProteinMg) != "null" || len(deleted.Nutrients) != 0 {
		t.Fatalf("deleted meal still contributed to the report: %+v", deleted)
	}
	read(first, reportDay, 7, "hit")
}

func TestNutrientReportUsesActivePreparedPortionRevision(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	batch, ingredientProductID := weighedBatchFixture(t, store, handler, new(800))
	secondIngredient, err := store.ResolvePurchasedProduct(t.Context(), owner, "Второй тестовый ингредиент")
	if err != nil || secondIngredient.ProductID == "" {
		t.Fatalf("second ingredient: %+v, %v", secondIngredient, err)
	}
	addB12 := func(productID string, energy, protein, amount int64, second bool) {
		t.Helper()
		rows := append(weighedIngredientComposition(energy, protein, second), nutrition.ProductNutrientInput{
			NutrientCode: "vitamin_b12", Unit: "ug", BasisUnit: "g", BasisMilli: 100000, AmountMilli: &amount,
		})
		publishWeighedTestComposition(t, store, productID, rows)
	}
	// 0.2 µg per 100 g of the first ingredient gives 0.4 µg in the 200 g portion.
	addB12(ingredientProductID, 100000, 10000, 200, false)
	addB12(secondIngredient.ProductID, 836800, 20000, 0, true)
	portions := preparedBatchesPath + "/" + batch.ID + "/portions"
	created := decode[nutrition.Meal](t, request(handler, http.MethodPost, portions, "report-prepared-create",
		fmt.Sprintf(`{"date":%q,"grams":200}`, weighedMealDate)), http.StatusCreated)
	if created.Grams != 200 || created.Revision != 1 || created.ProteinMg == nil || *created.ProteinMg != 40_000 {
		t.Fatalf("initial prepared portion = %+v", created)
	}
	expectPreparedBatchFraction(t, handler, batch.ID, 3, 4)

	reportDay := func(meals int64, energy string, protein int64, nutrients ...nutrition.NutrientReportAmount) nutrition.NutrientReportDay {
		return nutrition.NutrientReportDay{
			WeekDaySummary: nutrition.WeekDaySummary{
				Summary: nutrition.Summary{
					Date: weighedMealDate, MealCount: meals, ProteinCount: meals, KnownProtein: &protein,
					TotalProteinMg: &nutrition.AmountRange{Min: protein, Max: protein},
				},
				KnownEnergyKcal: &energy, MealsWithEnergy: meals,
			},
			Nutrients: nutrients,
		}
	}
	amount := func(code, grams string, meals int64) nutrition.NutrientReportAmount {
		return nutrition.NutrientReportAmount{NutrientCode: code, KnownAmountG: grams, MealsWithAmount: meals}
	}
	read := func(days int, cache string, want nutrition.NutrientReportDay) string {
		t.Helper()
		path := fmt.Sprintf("%s%s?days=%d", nutrientReportTestPath, weighedMealDate, days)
		response := request(handler, http.MethodGet, path, "", "")
		got := decode[nutrition.NutrientReport](t, response, http.StatusOK)
		if got.To != weighedMealDate || len(got.Days) != days || response.Header().Get(nutrientReportCacheHeader) != cache {
			t.Fatalf("wrong %d-day report window or %s cache header: %+v %v", days, cache, got, response.Header())
		}
		if day := got.Days[days-1]; !reflect.DeepEqual(day, want) {
			t.Fatalf("%d-day report (%s): nutrients = %+v, want %+v; summary = %+v, want %+v",
				days, cache, day.Nutrients, want.Nutrients, day.WeekDaySummary, want.WeekDaySummary)
		}
		return response.Body.String()
	}
	readColdAndWarm := func(want nutrition.NutrientReportDay) [2]string {
		t.Helper()
		var reports [2]string
		for i, days := range []int{7, 30} {
			reports[i] = read(days, "miss", want)
			if read(days, "hit", want) != reports[i] {
				t.Fatalf("%d-day report changed after warming the cache", days)
			}
		}
		overview := decode[nutrition.WakeFoodDayOverview](t, request(handler, http.MethodGet,
			"/v1/nutrition/food-days/"+weighedMealDate+"/overview", "", ""), http.StatusOK)
		if !reflect.DeepEqual(overview.Summary, want.WeekDaySummary) {
			t.Fatalf("food day and period totals disagree: %+v, want %+v", overview.Summary, want.WeekDaySummary)
		}
		return reports
	}
	readColdAndWarm(reportDay(1, "400", 40_000,
		amount("carbohydrate", "36", 1), amount("fat", "10", 1), amount("fiber", "0", 1),
		amount("iodine", "0.00004", 1), amount("vitamin_b12", "0.0000004", 1)))

	adjust := func() nutrition.Meal {
		t.Helper()
		return decode[nutrition.Meal](t, request(handler, http.MethodPatch, "/v1/meals/"+created.ID+"/prepared-portion",
			"report-prepared-adjust", `{"revision":1,"grams":100}`), http.StatusOK)
	}
	adjusted := adjust()
	if adjusted.ID != created.ID || adjusted.Date != created.Date || !adjusted.RecordedAt.Equal(created.RecordedAt) ||
		adjusted.Revision != 2 || adjusted.Grams != 100 || adjusted.ProteinMg == nil || *adjusted.ProteinMg != 20_000 {
		t.Fatalf("adjusted prepared portion = %+v", adjusted)
	}
	expectPreparedBatchFraction(t, handler, batch.ID, 7, 8)
	want := reportDay(1, "200", 20_000,
		amount("carbohydrate", "18", 1), amount("fat", "5", 1), amount("fiber", "0", 1),
		amount("iodine", "0.00002", 1), amount("vitamin_b12", "0.0000002", 1))
	editedReports := readColdAndWarm(want)
	if replay := adjust(); !reflect.DeepEqual(replay, adjusted) {
		t.Fatalf("exact replay changed the correction receipt: %+v", replay)
	}
	for i, days := range []int{7, 30} {
		if read(days, "hit", want) != editedReports[i] {
			t.Fatalf("exact replay changed the cached %d-day report", days)
		}
	}
	expectPreparedBatchFraction(t, handler, batch.ID, 7, 8)
	for _, ingredient := range batch.Ingredients {
		expectStockBalance(t, handler, ingredient.LotID, 0)
	}
	snapshot := decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if snapshot.Cursor != 2 || !reflect.DeepEqual(snapshot.Meals, []nutrition.Meal{adjusted}) {
		t.Fatalf("portion correction or replay changed the meal history unexpectedly: %+v", snapshot)
	}

	// The ordinary meal has its own known zero and contributes iron that is missing from the batch.
	expectStatus(t, request(handler, http.MethodPost, "/v1/meals", "report-ordinary-with-prepared",
		fmt.Sprintf(`{"name":"Тестовый ингредиент","date":%q,"grams":100,"product_id":%q}`, weighedMealDate, ingredientProductID)), http.StatusCreated)
	read(7, "miss", reportDay(2, "300", 30_000,
		amount("carbohydrate", "26", 2), amount("fat", "7", 2), amount("fiber", "0", 2),
		amount("iodine", "0.00003", 2), amount("iron", "0.002", 1), amount("vitamin_b12", "0.0000004", 2)))
}

func TestNutrientReportUsesActiveMealsAndPinnedCompositions(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	product, err := store.CreateProduct(t.Context(), owner, "Тестовая пища для отчёта")
	if err != nil {
		t.Fatal(err)
	}
	composition := func(nutrients ...nutrition.ProductNutrientInput) string {
		t.Helper()
		version, err := store.RecordProductComposition(t.Context(), owner, product.ID, nutrition.ProductCompositionInput{
			SourceURL: "https://example.test/label", Nutrients: nutrients,
		})
		if err != nil {
			t.Fatal(err)
		}
		return version.ID
	}
	amount := func(code, unit string, milli int64) nutrition.ProductNutrientInput {
		return nutrition.ProductNutrientInput{NutrientCode: code, Unit: unit, BasisUnit: "g", BasisMilli: 100000, AmountMilli: &milli}
	}
	add := func(client http.Handler, operation, body string) nutrition.Meal {
		t.Helper()
		return decode[nutrition.Meal](t, request(client, http.MethodPost, "/v1/meals", operation, body), http.StatusCreated)
	}
	const leapDay, end = "2024-02-29", "2024-03-03"
	sodium := amount("sodium", "mg", 100000)
	sodium.BasisUnit = "ml"
	first := composition(amount("energy", "kj", 627600), amount("protein", "g", 12000), amount("iron", "g", 1),
		amount("fiber", "g", 7000), amount("fat", "g", 2000), amount("carbohydrate", "mg", 22222222), sodium,
		nutrition.ProductNutrientInput{NutrientCode: "magnesium", Unit: "mg", BasisUnit: "g", BasisMilli: 100000,
			Range: &nutrition.ProductNutrientRange{MinMilli: 1000, MaxMilli: 3000}},
	)
	firstMeal := add(handler, "first-report-meal", fmt.Sprintf(`{"name":"Первая порция","date":%q,"grams":125,
		"consumed_at":"2024-03-01T04:30:00+03:00","composition_version_id":%q}`, leapDay, first))
	second := composition(amount("iron", "mg", 1250), amount("fiber", "g", 0), amount("vitamin_c", "kcal", 1000))
	add(handler, "second-report-meal", fmt.Sprintf(`{"name":"Вторая порция","date":%q,"grams":100,"composition_version_id":%q}`, leapDay, second))
	third := composition(amount("iron", "ug", 500000), amount("iodine", "ug", 1))
	thirdMeal := add(handler, "third-report-meal", fmt.Sprintf(`{"name":"Третья порция","date":%q,"grams":100,"composition_version_id":%q}`, leapDay, third))

	expectStatus(t, request(handler, http.MethodPost, householdMealsPath, "estimated-report-meal",
		strings.Replace(spoonMealBody, "2026-11-24", leapDay, 1)), http.StatusCreated)
	zero := composition(amount("energy", "kcal", 0), amount("protein", "g", 0), amount("zinc", "mg", 0))
	add(handler, "report-zero", fmt.Sprintf(`{"name":"Тестовый чай","date":"2024-02-28","grams":100,"composition_version_id":%q}`, zero))
	add(handler, "report-start", `{"name":"Начало длинного окна","date":"2024-02-03","grams":100,"protein_mg_per_100g":2000}`)
	add(handler, "before-report", `{"name":"До окна","date":"2024-02-02","grams":100,"protein_mg_per_100g":4000}`)
	add(handler, "after-report", `{"name":"После окна","date":"2024-03-04","grams":100,"protein_mg_per_100g":6000}`)
	add(other, "foreign-report-meal", `{"name":"Запись другого владельца","date":"2024-02-29","grams":100,"protein_mg_per_100g":5000}`)

	read := func(client http.Handler, date string, days int) nutrientReportResponse {
		t.Helper()
		response := request(client, http.MethodGet, fmt.Sprintf("%s%s?days=%d", nutrientReportTestPath, date, days), "", "")
		got := decode[nutrientReportResponse](t, response, http.StatusOK)
		if got.To != date || len(got.Days) != days || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("wrong report window or cache header: %+v %v", got, response.Header())
		}
		ending, err := time.Parse(time.DateOnly, date)
		if err != nil {
			t.Fatal(err)
		}
		start := ending.AddDate(0, 0, 1-days)
		if got.From != start.Format(time.DateOnly) {
			t.Fatalf("report starts on %s, expected %s", got.From, start)
		}
		for i, day := range got.Days {
			if day.Date != start.AddDate(0, 0, i).Format(time.DateOnly) || day.Nutrients == nil {
				t.Fatalf("non-calendar date or omitted nutrients array at %d: %+v", i, day)
			}
		}
		return got
	}
	assertExtras := func(day nutrientReportDayResponse, want ...nutrientReportAmountResponse) {
		t.Helper()
		if !slices.Equal(day.Nutrients, want) {
			t.Fatalf("%s nutrients = %+v, want %+v", day.Date, day.Nutrients, want)
		}
	}
	before := read(handler, end, 7)
	week := decode[nutritionWeekResponse](t, request(handler, http.MethodGet, nutritionWeekTestPath+end, "", ""), http.StatusOK)
	for index, day := range before.Days {
		if !reflect.DeepEqual(day.nutritionWeekDayResponse, week.Days[index]) {
			t.Fatalf("%s report macros differ from week: %+v vs %+v", day.Date, day.nutritionWeekDayResponse, week.Days[index])
		}
	}
	const zeroIndex, leapIndex = 2, 3
	mainDay := before.Days[leapIndex]
	if mainDay.MealCount != 4 || mainDay.EnergyCount != 1 || string(mainDay.KnownEnergyKcal) != `"187.5"` ||
		mainDay.ProteinCount != 1 || string(mainDay.KnownProteinMg) != "15000" || mainDay.EstimatedProteinCount != 1 {
		t.Fatalf("wrong contributions on leap day: %+v", mainDay)
	}
	assertExtras(mainDay,
		nutrientReportAmountResponse{"carbohydrate", "27.777778", 1},
		nutrientReportAmountResponse{"fat", "2.5", 1},
		nutrientReportAmountResponse{"fiber", "8.75", 2},
		nutrientReportAmountResponse{"iodine", "0.000000001", 1},
		nutrientReportAmountResponse{"iron", "0.003", 3},
	)
	assertExtras(before.Days[zeroIndex], nutrientReportAmountResponse{"zinc", "0", 1})
	emptyDay := before.Days[0]
	if emptyDay.MealCount != 0 || string(emptyDay.KnownEnergyKcal) != "null" || string(emptyDay.KnownProteinMg) != "null" {
		t.Fatalf("empty date contains values: %+v", emptyDay)
	}
	assertExtras(emptyDay)

	long := read(handler, end, 30)
	if long.From != "2024-02-03" || string(long.Days[0].KnownProteinMg) != "2000" || !reflect.DeepEqual(long.Days[23:], before.Days) {
		t.Fatalf("long report does not include expected first date and seven-day suffix: %+v", long)
	}
	foreign := read(other, end, 7).Days[leapIndex]
	if foreign.MealCount != 1 || string(foreign.KnownProteinMg) != "5000" || string(foreign.KnownEnergyKcal) != "null" {
		t.Fatalf("wrong account data in report: %+v", foreign)
	}
	assertExtras(foreign)

	composition(amount("iron", "g", 8000))
	if got := read(handler, end, 7); !reflect.DeepEqual(got, before) {
		t.Fatalf("new composition changed a prior report: %+v", got)
	}
	expectStatus(t, request(handler, http.MethodPatch, "/v1/meals/"+firstMeal.ID+"/portion", "correct-report-meal",
		`{"revision":1,"grams":100}`), http.StatusOK)
	expectStatus(t, request(handler, http.MethodDelete, "/v1/meals/"+thirdMeal.ID+"?revision=1", "remove-report-meal", ""), http.StatusNoContent)
	after := read(handler, end, 7)
	modified := after.Days[leapIndex]
	if modified.MealCount != 3 || string(modified.KnownEnergyKcal) != `"150"` || string(modified.KnownProteinMg) != "12000" {
		t.Fatalf("report did not reflect the correction and deletion: %+v", modified)
	}
	assertExtras(modified,
		nutrientReportAmountResponse{"carbohydrate", "22.222222", 1},
		nutrientReportAmountResponse{"fat", "2", 1},
		nutrientReportAmountResponse{"fiber", "7", 2},
		nutrientReportAmountResponse{"iron", "0.00225", 2},
	)
	for index, day := range after.Days {
		if index != leapIndex && !reflect.DeepEqual(day, before.Days[index]) {
			t.Fatalf("report changed outside corrected date: %+v to %+v", before.Days[index], day)
		}
	}

	for _, boundary := range []string{"0001-01-30", "9999-12-31"} {
		empty := read(handler, boundary, 30)
		for _, day := range empty.Days {
			if day.MealCount != 0 || string(day.KnownEnergyKcal) != `null` || string(day.KnownProteinMg) != `null` {
				t.Fatalf("boundary date contains records: %+v", day)
			}
			assertExtras(day)
		}
	}
}
