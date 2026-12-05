package httpapi

import (
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"testing"
	"time"

	"lately/internal/nutrition"
)

func TestOrdinaryPortionCorrectionRefreshesBothNutrientReportWindows(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	ctx := t.Context()
	const reportDay = "2024-02-29"
	const name = "Тестовый йогурт"
	product := decode[nutrition.Product](t, request(handler, http.MethodPost, "/v1/products", "",
		`{"name":"Тестовый йогурт","identity":{"gtin":"036000291452"}}`), http.StatusCreated)
	const compositionBody = `{
		"source_url":"https://example.test/confirmed-report-label",
		"nutrients":[
			{"nutrient_code":"energy","unit":"kj","basis_milli":100000,"basis_unit":"g","amount_milli":627600},
			{"nutrient_code":"protein","unit":"g","basis_milli":100000,"basis_unit":"g","amount_milli":12000},
			{"nutrient_code":"fat","unit":"g","basis_milli":100000,"basis_unit":"g","amount_milli":2500},
			{"nutrient_code":"carbohydrate","unit":"g","basis_milli":100000,"basis_unit":"g","amount_milli":9500},
			{"nutrient_code":"fiber","unit":"g","basis_milli":100000,"basis_unit":"g","amount_milli":0}
		]
	}`
	version := decode[productCompositionResponse](t, request(handler, http.MethodPost,
		"/v1/products/"+product.ID+"/composition-versions", "report-confirmed-composition", compositionBody), http.StatusCreated)
	purchase := func(key string, quantity int64) nutrition.StockLot {
		t.Helper()
		return decode[nutrition.StockLot](t, request(handler, http.MethodPost, lotsPath+"/manual", key,
			fmt.Sprintf(`{"product_id":%q,"purchased_at":"2024-02-29T08:00:00Z","quantity_milli":%d,"quantity_unit":"piece"}`,
				product.ID, quantity)), http.StatusCreated)
	}
	linked := purchase("report-linked-lot", 2000)
	unrelated := purchase("report-other-lot", 3000)
	meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "report-linked-meal", fmt.Sprintf(`{
		"name":%q,"date":%q,"grams":150,"product_id":%q,
		"stock_debit":{"lot_id":%q,"quantity_milli":1000,"quantity_unit":"piece"}
	}`, name, reportDay, product.ID, linked.ID)), http.StatusCreated)
	unknown := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "report-unknown-meal",
		`{"name":"Тестовый приём без состава","date":"2024-02-29","grams":80}`), http.StatusCreated)
	if meal.CompositionVersionID == nil || *meal.CompositionVersionID != version.ID || meal.ProteinMg == nil || *meal.ProteinMg != 18000 ||
		unknown.ProteinMg != nil || unknown.EstimatedProteinMg != nil {
		t.Fatalf("unexpected nutrition evidence for report fixture: known=%+v unknown=%+v", meal, unknown)
	}
	mealPath := "/v1/meals/" + meal.ID
	expectOriginalStock := func() {
		t.Helper()
		expectMealStockDebit(t, request(handler, http.MethodGet, mealPath+"/stock-debit", "", ""),
			nutrition.StockDebitState{Status: "completed", Debit: &nutrition.StockDebit{
				LotID: linked.ID, QuantityMilli: 1000, QuantityUnit: "piece",
			}})
		expectStockBalance(t, handler, linked.ID, 1000)
		expectStockBalance(t, handler, unrelated.ID, 3000)
	}
	readDebitTime := func() time.Time {
		t.Helper()
		var count int
		var at time.Time
		if err := pool.QueryRow(ctx, `SELECT count(*), max(debited_at) FROM meal_stock_debits WHERE account_id=$1`,
			owner).Scan(&count, &at); err != nil || count != 1 {
			t.Fatalf("expected just the original physical debit: count=%d, error=%v", count, err)
		}
		return at
	}
	expectOriginalStock()
	debitedAt := readDebitTime()
	readSnapshot := func() nutrition.SyncSnapshot {
		t.Helper()
		return decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	}
	initial := readSnapshot()
	if initial.Cursor != 2 || len(initial.Meals) != 2 {
		t.Fatalf("initial food history does not have the two meals: %+v", initial)
	}

	readReport := func(days int, cache string) nutrientReportResponse {
		t.Helper()
		path := fmt.Sprintf("%s%s?days=%d", nutrientReportTestPath, reportDay, days)
		response := request(handler, http.MethodGet, path, "", "")
		got := decode[nutrientReportResponse](t, response, http.StatusOK)
		from := time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1-days).Format(time.DateOnly)
		if got.From != from || got.To != reportDay || len(got.Days) != days ||
			response.Header().Get(nutrientReportCacheHeader) != cache {
			t.Fatalf("wrong %d-day report or cache status: report=%+v headers=%v", days, got, response.Header())
		}
		return got
	}
	checkReports := func(protein int64, energy, carbohydrate, fat string) map[int]nutrientReportResponse {
		t.Helper()
		reports := make(map[int]nutrientReportResponse)
		for _, days := range []int{7, 30} {
			miss := readReport(days, "miss")
			last := miss.Days[days-1]
			want := []nutrientReportAmountResponse{
				{Code: "carbohydrate", KnownAmountG: carbohydrate, MealsWithAmount: 1},
				{Code: "fat", KnownAmountG: fat, MealsWithAmount: 1},
				{Code: "fiber", KnownAmountG: "0", MealsWithAmount: 1},
			}
			if last.Date != reportDay || last.MealCount != 2 || last.ProteinCount != 1 || last.EnergyCount != 1 ||
				string(last.KnownProteinMg) != strconv.FormatInt(protein, 10) || string(last.KnownEnergyKcal) != strconv.Quote(energy) ||
				last.EstimatedProteinCount != 0 || last.EstimatedProteinMg != nil ||
				!reflect.DeepEqual(last.TotalProteinMg, &nutrition.AmountRange{Min: protein, Max: protein}) ||
				!reflect.DeepEqual(last.Nutrients, want) {
				t.Fatalf("wrong %d-day totals or coverage: %+v, want nutrients %+v", days, last, want)
			}
			for _, empty := range miss.Days[:days-1] {
				if empty.MealCount != 0 || string(empty.KnownProteinMg) != "null" ||
					string(empty.KnownEnergyKcal) != "null" || len(empty.Nutrients) != 0 {
					t.Fatalf("unlogged day %s acquired values: %+v", empty.Date, empty)
				}
			}
			if hit := readReport(days, "hit"); !reflect.DeepEqual(hit, miss) {
				t.Fatalf("cached %d-day result changed: %+v", days, hit)
			}
			reports[days] = miss
		}
		return reports
	}
	expectDaily := func(protein int64) {
		t.Helper()
		day := decode[nutrition.Summary](t, request(handler, http.MethodGet, "/v1/nutrition/days/"+reportDay, "", ""), http.StatusOK)
		want := nutrition.Summary{Date: reportDay, MealCount: 2, ProteinCount: 1, KnownProtein: &protein,
			TotalProteinMg: &nutrition.AmountRange{Min: protein, Max: protein}}
		if !reflect.DeepEqual(day, want) {
			t.Fatalf("wrong daily protein and coverage: got %+v want %+v", day, want)
		}
	}
	expectDaily(18000)
	checkReports(18000, "225", "14.25", "3.75")

	correct := func() nutrition.Meal {
		t.Helper()
		return decode[nutrition.Meal](t, request(handler, http.MethodPatch, mealPath+"/portion", "report-mass-correction",
			`{"revision":1,"grams":100}`), http.StatusOK)
	}
	corrected := correct()
	if corrected.ID != meal.ID || corrected.Revision != meal.Revision+1 || corrected.Grams != 100 ||
		corrected.Date != meal.Date || !corrected.RecordedAt.Equal(meal.RecordedAt) ||
		corrected.CompositionVersionID == nil || *corrected.CompositionVersionID != version.ID ||
		corrected.ProteinMg == nil || *corrected.ProteinMg != 12000 {
		t.Fatalf("ordinary correction changed the recorded meal identity or evidence: %+v", corrected)
	}
	expectOriginalStock()
	expectDaily(12000)
	after := checkReports(12000, "150", "9.5", "2.5")
	correctedSnapshot := readSnapshot()
	if correctedSnapshot.Cursor != initial.Cursor+1 || len(correctedSnapshot.Meals) != 2 {
		t.Fatalf("one correction should publish exactly one meal change: %+v", correctedSnapshot)
	}

	if replay := correct(); !reflect.DeepEqual(replay, corrected) {
		t.Fatalf("retry returned a different revision or portion: %+v", replay)
	}
	if replayed := readSnapshot(); !reflect.DeepEqual(replayed, correctedSnapshot) {
		t.Fatalf("retry changed the saved meals or sync cursor: %+v", replayed)
	}
	for _, days := range []int{7, 30} {
		if hit := readReport(days, "hit"); !reflect.DeepEqual(hit, after[days]) {
			t.Fatalf("retry changed cached %d-day totals: %+v", days, hit)
		}
	}
	expectOriginalStock()
	if replayedAt := readDebitTime(); !replayedAt.Equal(debitedAt) {
		t.Fatalf("correction or retry replaced the original debit: before=%v after=%v", debitedAt, replayedAt)
	}
}
