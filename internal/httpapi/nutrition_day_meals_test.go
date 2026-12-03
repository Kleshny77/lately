package httpapi

import (
	"cmp"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"lately/internal/nutrition"
)

func TestNutritionDayMealsRequiresSessionAndValidDate(t *testing.T) {
	handler := NewHandler(nil, testSessions{account: owner})
	path := "/v1/nutrition/days/2026-11-24/meals"
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodGet, path, "", ""))
	expectUnauthorized(t, requestWithToken(handler, "unrelated-token", http.MethodGet, path, "", ""))
	for _, invalidDate := range []string{"2026-02-29", "2026-11-4", "0000-11-24"} {
		reply := request(handler, http.MethodGet, "/v1/nutrition/days/"+invalidDate+"/meals", "", "")
		if got := decode[apiError](t, reply, http.StatusBadRequest); got.Code != "invalid_request" || got.Field != "date" {
			t.Fatalf("invalid date response: %+v", got)
		}
	}
}

func TestNutritionDayMealsExplainsWeekCoverage(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	const day = "2026-11-24"
	const emptyDay = "2026-11-23"
	path := "/v1/nutrition/days/" + day + "/meals"
	product, err := store.CreateProduct(t.Context(), owner, "Тестовая еда")
	if err != nil {
		t.Fatal(err)
	}
	composition := func(energy, protein int64) string {
		t.Helper()
		version, err := store.RecordProductComposition(t.Context(), owner, product.ID, nutrition.ProductCompositionInput{
			SourceURL: "https://example.test/label",
			Nutrients: []nutrition.ProductNutrientInput{
				{NutrientCode: "energy", Unit: "kcal", BasisUnit: "g", BasisMilli: 100000, AmountMilli: &energy},
				{NutrientCode: "protein", Unit: "g", BasisUnit: "g", BasisMilli: 100000, AmountMilli: &protein},
			},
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
	known := add(handler, "known-day-meal", fmt.Sprintf(`{"name":"Известная порция","date":%q,"grams":100,"composition_version_id":%q}`, day, composition(600000, 25000)))
	unknown := add(handler, "unknown-day-meal", fmt.Sprintf(`{"name":"Неизвестный состав","date":%q,"grams":100}`, day))
	zero := add(handler, "zero-day-meal", fmt.Sprintf(`{"name":"Чай","date":%q,"grams":100,"composition_version_id":%q}`, day, composition(0, 0)))
	estimate := decode[nutrition.Meal](t, request(handler, http.MethodPost, householdMealsPath, "estimated-day-meal", spoonMealBody), http.StatusCreated)
	removed := add(handler, "removed-day-meal", fmt.Sprintf(`{"name":"Удалённая еда","date":%q,"grams":100}`, day))
	expectStatus(t, request(handler, http.MethodDelete, "/v1/meals/"+removed.ID+"?revision=1", "remove-day-meal", ""), http.StatusNoContent)
	add(handler, "other-date-meal", `{"name":"Другой день","date":"2026-11-22","grams":100}`)
	foreign := add(other, "different-owner-meal", fmt.Sprintf(`{"name":"Приём другого владельца","date":%q,"grams":100}`, day))

	wantEntries := []nutrition.DayMealPortion{
		{ID: known.ID, Name: known.Name, EnergyKcal: new("600"), ProteinMg: new(int64(25000))},
		{ID: unknown.ID, Name: unknown.Name},
		{ID: zero.ID, Name: zero.Name, EnergyKcal: new("0"), ProteinMg: new(int64(0))},
		{ID: estimate.ID, Name: estimate.Name, EstimatedProteinMg: &nutrition.AmountRange{Min: 3000, Max: 3750}},
	}
	meals := map[string]nutrition.Meal{known.ID: known, unknown.ID: unknown, zero.ID: zero, estimate.ID: estimate}
	slices.SortFunc(wantEntries, func(a, b nutrition.DayMealPortion) int {
		return cmp.Or(meals[a.ID].RecordedAt.Compare(meals[b.ID].RecordedAt), cmp.Compare(a.ID, b.ID))
	})
	response := request(handler, http.MethodGet, path, "", "")
	if got := decode[nutrition.DayMeals](t, response, http.StatusOK); !reflect.DeepEqual(got, nutrition.DayMeals{Date: day, Meals: wantEntries}) {
		t.Fatalf("unexpected day's contributions: %s", response.Body)
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected cache header: %v", response.Header())
	}
	wantOther := nutrition.DayMeals{Date: day, Meals: []nutrition.DayMealPortion{{ID: foreign.ID, Name: foreign.Name}}}
	if got := decode[nutrition.DayMeals](t, request(other, http.MethodGet, path, "", ""), http.StatusOK); !reflect.DeepEqual(got, wantOther) {
		t.Fatalf("other account received unexpected contributions: %+v", got)
	}
	empty := request(handler, http.MethodGet, "/v1/nutrition/days/"+emptyDay+"/meals", "", "")
	if got := decode[nutrition.DayMeals](t, empty, http.StatusOK); !reflect.DeepEqual(got, nutrition.DayMeals{Date: emptyDay, Meals: []nutrition.DayMealPortion{}}) {
		t.Fatalf("expected an empty array: %s", empty.Body)
	}

	week := decode[nutrition.WeekSummary](t, request(handler, http.MethodGet, "/v1/nutrition/weeks/"+day, "", ""), http.StatusOK)
	wantSummary := nutrition.WeekDaySummary{
		Summary: nutrition.Summary{
			Date: day, MealCount: 4, ProteinCount: 2, KnownProtein: new(int64(25000)),
			EstimatedProteinMg: &nutrition.AmountRange{Min: 3000, Max: 3750},
			TotalProteinMg:     &nutrition.AmountRange{Min: 28000, Max: 28750},
		},
		KnownEnergyKcal: new("600"), MealsWithEnergy: 2, EstimatedProteinCount: 1,
	}
	if len(week.Days) != 7 || !reflect.DeepEqual(week.Days[6], wantSummary) {
		t.Fatalf("week disagrees with the day's contributions: %+v", week)
	}
}
