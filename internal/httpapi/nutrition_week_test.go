package httpapi

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"lately/internal/nutrition"
)

const nutritionWeekTestPath = "/v1/nutrition/weeks/"

type nutritionWeekDayResponse struct {
	Date                  string                 `json:"date"`
	MealCount             int                    `json:"meal_count"`
	KnownEnergyKcal       json.RawMessage        `json:"known_energy_kcal"`
	EnergyCount           int                    `json:"meals_with_energy"`
	KnownProteinMg        json.RawMessage        `json:"known_protein_mg"`
	ProteinCount          int                    `json:"meals_with_protein"`
	EstimatedProteinCount int                    `json:"meals_with_estimated_protein"`
	EstimatedProteinMg    *nutrition.AmountRange `json:"estimated_protein_mg,omitempty"`
	TotalProteinMg        *nutrition.AmountRange `json:"total_protein_mg,omitempty"`
}

type nutritionWeekResponse struct {
	From string                     `json:"from"`
	To   string                     `json:"to"`
	Days []nutritionWeekDayResponse `json:"days"`
}

func TestNutritionWeekRequiresSessionAndValidEndingDate(t *testing.T) {
	handler := NewHandler(nil, testSessions{account: owner})
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodGet, nutritionWeekTestPath+"2024-03-03", "", ""))
	expectUnauthorized(t, requestWithToken(handler, "other-token", http.MethodGet, nutritionWeekTestPath+"2024-03-03", "", ""))
	for _, end := range []string{"2024-2-29", "2024-02-30", "0000-12-31", "0001-01-06", "10000-01-01"} {
		t.Run(end, func(t *testing.T) {
			got := decode[apiError](t, request(handler, http.MethodGet, nutritionWeekTestPath+end, "", ""), http.StatusBadRequest)
			if got.Code != "invalid_request" || got.Field != "date" {
				t.Fatalf("invalid ending date: %+v", got)
			}
		})
	}
}

func TestNutritionWeekPreservesCoverageAndReflectsOnlyChangedDays(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	product, err := store.CreateProduct(t.Context(), owner, "Тестовая пища")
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
	add := func(handler http.Handler, operation, body string) nutrition.Meal {
		t.Helper()
		return decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", operation, body), http.StatusCreated)
	}
	known := composition(
		nutrition.ProductNutrientInput{NutrientCode: "energy", Unit: "kj", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(627601))},
		nutrition.ProductNutrientInput{NutrientCode: "protein", Unit: "g", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(12000))},
	)
	correctable := add(handler, "timed-pinned", fmt.Sprintf(`{"name":"Тестовый приём","date":"2024-02-26","grams":125,
		"consumed_at":"2024-02-27T05:30:00+03:00","composition_version_id":%q}`, known))
	add(handler, "pinned", fmt.Sprintf(`{"name":"Вторая порция","date":"2024-02-26","grams":150,"composition_version_id":%q}`, known))
	expectStatus(t, request(handler, http.MethodPost, householdMealsPath, "estimated-spoons",
		strings.Replace(spoonMealBody, "2026-11-24", "2024-02-26", 1)), http.StatusCreated)

	zero := composition(
		nutrition.ProductNutrientInput{NutrientCode: "energy", Unit: "kcal", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(0))},
		nutrition.ProductNutrientInput{NutrientCode: "protein", Unit: "g", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(0))},
	)
	add(handler, "known-zero", fmt.Sprintf(`{"name":"Тестовый чай","date":"2024-02-28","grams":200,"composition_version_id":%q}`, zero))
	rangeOnly := composition(nutrition.ProductNutrientInput{
		NutrientCode: "energy", Unit: "kcal", BasisUnit: "g", BasisMilli: 100000,
		Range: &nutrition.ProductNutrientRange{MinMilli: 1000, MaxMilli: 3000},
	})
	add(handler, "without-exact-energy", fmt.Sprintf(`{"name":"Тестовая порция","date":"2024-02-29","grams":50,"composition_version_id":%q}`, rangeOnly))

	removable := add(handler, "removable", fmt.Sprintf(`{"name":"Последняя запись дня","date":"2024-03-01","grams":100,"composition_version_id":%q}`, known))
	add(handler, "only-protein", `{"name":"Белок по этикетке","date":"2024-03-02","grams":150,"protein_mg_per_100g":2000}`)
	large := composition(nutrition.ProductNutrientInput{
		NutrientCode: "energy", Unit: "kcal", BasisUnit: "g", BasisMilli: 13, AmountMilli: new(int64(math.MaxInt64)),
	})
	add(handler, "large-energy", fmt.Sprintf(`{"name":"Граничное значение","date":"2024-03-03","grams":80,"composition_version_id":%q}`, large))
	add(handler, "before-week", `{"name":"До недели","date":"2024-02-25","grams":30,"protein_mg_per_100g":1000}`)
	add(handler, "after-week", `{"name":"После недели","date":"2024-03-04","grams":30,"protein_mg_per_100g":1000}`)
	add(other, "foreign-meal", `{"name":"Запись другого владельца","date":"2024-02-27","grams":50,"protein_mg_per_100g":1000}`)

	read := func(handler http.Handler, to string) nutritionWeekResponse {
		t.Helper()
		response := request(handler, http.MethodGet, nutritionWeekTestPath+to, "", "")
		got := decode[nutritionWeekResponse](t, response, http.StatusOK)
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("private summary cache header: %v", response.Header())
		}
		return got
	}
	assertWeek := func(got, want nutritionWeekResponse) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(want)
			t.Fatalf("week = %s; want %s", gotJSON, wantJSON)
		}
	}
	noNutrition := func(date string, count int) nutritionWeekDayResponse {
		return nutritionWeekDayResponse{Date: date, MealCount: count, KnownEnergyKcal: json.RawMessage("null"), KnownProteinMg: json.RawMessage("null")}
	}
	const from, to = "2024-02-26", "2024-03-03"
	emptyDay := noNutrition("2024-02-27", 0)
	days := []nutritionWeekDayResponse{
		{
			Date: from, MealCount: 3, EnergyCount: 2, KnownEnergyKcal: json.RawMessage(`"412.500658"`),
			ProteinCount: 2, KnownProteinMg: json.RawMessage("33000"), EstimatedProteinCount: 1,
			EstimatedProteinMg: &nutrition.AmountRange{Min: 3000, Max: 3750}, TotalProteinMg: &nutrition.AmountRange{Min: 36000, Max: 36750},
		},
		emptyDay,
		{
			Date: "2024-02-28", MealCount: 1, EnergyCount: 1, KnownEnergyKcal: json.RawMessage(`"0"`),
			ProteinCount: 1, KnownProteinMg: json.RawMessage("0"), TotalProteinMg: &nutrition.AmountRange{},
		},
		noNutrition("2024-02-29", 1),
		{
			Date: "2024-03-01", MealCount: 1, EnergyCount: 1, KnownEnergyKcal: json.RawMessage(`"150.000239"`),
			ProteinCount: 1, KnownProteinMg: json.RawMessage("12000"), TotalProteinMg: &nutrition.AmountRange{Min: 12000, Max: 12000},
		},
		{
			Date: "2024-03-02", MealCount: 1, KnownEnergyKcal: json.RawMessage("null"),
			ProteinCount: 1, KnownProteinMg: json.RawMessage("3000"), TotalProteinMg: &nutrition.AmountRange{Min: 3000, Max: 3000},
		},
		{
			Date: to, MealCount: 1, EnergyCount: 1, KnownEnergyKcal: json.RawMessage(`"56759212534490928043.076923"`),
			KnownProteinMg: json.RawMessage("null"),
		},
	}

	want := nutritionWeekResponse{From: from, To: to, Days: days}
	before := read(handler, to)
	assertWeek(before, want)
	assertWeekEnergyMatchesCSV(t, handler, before)

	foreign := read(other, to)
	foreignDay := noNutrition(emptyDay.Date, 1)
	foreignDay.ProteinCount = 1
	foreignDay.KnownProteinMg = json.RawMessage("500")
	foreignDay.TotalProteinMg = &nutrition.AmountRange{Min: 500, Max: 500}
	foreignDays := make([]nutritionWeekDayResponse, len(days))
	for index, day := range days {
		foreignDays[index] = noNutrition(day.Date, 0)
	}
	foreignDays[1] = foreignDay
	assertWeek(foreign, nutritionWeekResponse{From: from, To: to, Days: foreignDays})

	expectStatus(t, request(handler, http.MethodPatch, "/v1/meals/"+correctable.ID+"/portion",
		"correct-week-meal", `{"revision":1,"grams":100}`), http.StatusOK)
	days[0].KnownEnergyKcal = json.RawMessage(`"375.000598"`)
	days[0].KnownProteinMg = json.RawMessage("30000")
	days[0].TotalProteinMg = &nutrition.AmountRange{Min: 33000, Max: 33750}
	assertWeek(read(handler, to), want)

	expectStatus(t, request(handler, http.MethodDelete, "/v1/meals/"+removable.ID+"?revision=1",
		"remove-week-meal", ""), http.StatusNoContent)
	days[4] = noNutrition("2024-03-01", 0)
	after := read(handler, to)
	assertWeek(after, want)
	assertWeekEnergyMatchesCSV(t, handler, after)

	for _, bounds := range [][2]string{{"0001-01-01", "0001-01-07"}, {"9999-12-25", "9999-12-31"}} {
		empty := read(handler, bounds[1])
		if empty.From != bounds[0] || empty.To != bounds[1] || len(empty.Days) != 7 ||
			empty.Days[0].Date != bounds[0] || empty.Days[6].Date != bounds[1] {
			t.Fatalf("wrong empty week for %v: %+v", bounds, empty)
		}
		for _, day := range empty.Days {
			if !reflect.DeepEqual(day, noNutrition(day.Date, 0)) {
				t.Fatalf("unexpected record outside known history: %+v", day)
			}
		}
	}
}

func assertWeekEnergyMatchesCSV(t *testing.T, handler http.Handler, week nutritionWeekResponse) {
	t.Helper()
	path := mealExportPath + "?from=" + week.From + "&to=" + week.To
	rows := parseMealExportCSV(t, request(handler, http.MethodGet, path, "", ""))
	dateColumn, energyColumn := slices.Index(rows[0], "date"), slices.Index(rows[0], "energy_kcal")
	if dateColumn < 0 || energyColumn < 0 {
		t.Fatalf("missing CSV columns: %v", rows[0])
	}
	for _, day := range week.Days {
		var calories big.Rat
		var knownCount int
		for _, row := range rows[1:] {
			if row[dateColumn] != day.Date || row[energyColumn] == "" {
				continue
			}
			value, ok := new(big.Rat).SetString(row[energyColumn])
			if !ok {
				t.Fatalf("invalid CSV energy %q", row[energyColumn])
			}
			calories.Add(&calories, value)
			knownCount++
		}
		want := "null"
		if knownCount > 0 {
			want = fmt.Sprintf("%q", strings.TrimRight(strings.TrimRight(calories.FloatString(6), "0"), "."))
		}
		if day.EnergyCount != knownCount || string(day.KnownEnergyKcal) != want {
			t.Fatalf("%s energy %s (%d entries), CSV total %s (%d entries)",
				day.Date, day.KnownEnergyKcal, day.EnergyCount, want, knownCount)
		}
	}
}
