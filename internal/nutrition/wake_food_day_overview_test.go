package nutrition

import (
	"reflect"
	"testing"
)

func TestWakeFoodDayOverviewUsesActualTimeWithoutRewritingRecordedDate(t *testing.T) {
	fixture := openInventoryFixture(t)
	store, ctx := fixture.store, t.Context()
	const previous, night, following = "2026-12-03", "2026-12-04", "2026-12-05"
	const remote, far = "2027-01-05", "2026-10-10"
	confirmWakeNight(t, store, night, "2026-12-04T02:00:00Z", "2026-12-04T07:00:00Z")
	confirmWakeNight(t, store, following, "2026-12-05T02:00:00Z", "2026-12-05T07:00:00Z")
	confirmWakeNight(t, store, remote, "2027-01-05T02:00:00Z", "2027-01-05T07:00:00Z")

	product, err := store.CreateProduct(ctx, inventoryOwner, "Synthetic food")
	if err != nil {
		t.Fatal(err)
	}
	composition, err := store.RecordProductComposition(ctx, inventoryOwner, product.ID, ProductCompositionInput{
		SourceURL: "https://example.test/label",
		Nutrients: []ProductNutrientInput{
			{NutrientCode: "energy", Unit: "kcal", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(12345))},
			{NutrientCode: "protein", Unit: "g", BasisUnit: "g", BasisMilli: 100000, AmountMilli: new(int64(2000))},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	inbound, err := store.Create(ctx, inventoryOwner, "remote-inbound", CreateMeal{
		Name: "Remote inbound", Date: far, Grams: 100, CompositionVersionID: &composition.ID,
		ConsumedAt: new(foodDayTestTime(t, "2026-12-04T03:00:00.123456Z")),
	})
	if err != nil {
		t.Fatal(err)
	}
	outbound := addWakeFoodDayTestMeal(t, store, "remote-outbound", previous, "2027-01-05T05:00:00Z")
	exactWake := addWakeFoodDayTestMeal(t, store, "exact-wake", previous, "2026-12-04T07:00:00Z")
	midpoint := addWakeFoodDayTestMeal(t, store, "midpoint", night, "2026-12-04T04:30:00Z")
	dateOnly := addWakeFoodDayTestMeal(t, store, "date-only", previous, "")
	awake := addWakeFoodDayTestMeal(t, store, "between-wakes", following, "2026-12-04T23:00:00Z")
	gap := addWakeFoodDayTestMeal(t, store, "gap-without-adjacent-night", following, "2026-12-15T01:00:00Z")

	previousDay := expectWakeFoodDayMeals(t, store, previous, map[string]WakeFoodDayBasis{
		inbound.ID: WakeFoodDayConfirmedWake, dateOnly.ID: WakeFoodDayRecordedDate,
	})
	if previousDay.Summary.KnownEnergyKcal == nil || *previousDay.Summary.KnownEnergyKcal != "12.345" ||
		previousDay.Summary.MealsWithEnergy != 1 || previousDay.Summary.KnownProtein == nil ||
		*previousDay.Summary.KnownProtein != 6000 || previousDay.Summary.ProteinCount != 2 {
		t.Fatalf("unexpected nutrition for the selected IDs: %+v", previousDay.Summary)
	}
	for _, meal := range previousDay.Meals {
		switch meal.ID {
		case inbound.ID:
			if meal.RecordedDate != far || meal.ConsumedAt == nil || !meal.ConsumedAt.Equal(*inbound.ConsumedAt) ||
				meal.EnergyKcal == nil || *meal.EnergyKcal != "12.345" {
				t.Fatalf("timed meal lost its source values: %+v", meal)
			}
		case dateOnly.ID:
			if meal.RecordedDate != previous || meal.ConsumedAt != nil || meal.EnergyKcal != nil {
				t.Fatalf("date-only meal unexpectedly gained values: %+v", meal)
			}
		}
	}

	expectWakeFoodDayMeals(t, store, night, map[string]WakeFoodDayBasis{
		exactWake.ID: WakeFoodDayConfirmedWake, midpoint.ID: WakeFoodDayRecordedDate, awake.ID: WakeFoodDayConfirmedWake,
	})
	expectWakeFoodDayMeals(t, store, following, map[string]WakeFoodDayBasis{gap.ID: WakeFoodDayRecordedDate})
	expectWakeFoodDayMeals(t, store, remote, map[string]WakeFoodDayBasis{outbound.ID: WakeFoodDayConfirmedWake})
	empty := expectWakeFoodDayMeals(t, store, far, nil)
	if empty.Summary.KnownEnergyKcal != nil || empty.Summary.KnownProtein != nil || empty.Summary.TotalProteinMg != nil {
		t.Fatalf("empty day acquired totals: %+v", empty.Summary)
	}
	for _, before := range []Meal{inbound, outbound, exactWake, midpoint, dateOnly, awake, gap} {
		after, err := store.Meal(ctx, inventoryOwner, before.ID)
		if err != nil || !reflect.DeepEqual(after, before) {
			t.Fatalf("projection rewrote meal %q: before=%+v after=%+v error=%v", before.ID, before, after, err)
		}
	}
}

func TestWakeFoodDayOverviewOverlappingNightsAndWithdrawnMiddleNight(t *testing.T) {
	store := openInventoryFixture(t).store
	const first, middle, last = "2026-12-04", "2026-12-05", "2026-12-06"
	confirmWakeNight(t, store, first, "2026-12-04T02:00:00Z", "2026-12-04T20:00:00Z")
	confirmWakeNight(t, store, middle, "2026-12-04T18:00:00Z", "2026-12-05T07:00:00Z")
	confirmWakeNight(t, store, last, "2026-12-06T02:00:00Z", "2026-12-06T07:00:00Z")

	overlap := addWakeFoodDayTestMeal(t, store, "overlap", last, "2026-12-04T19:00:00Z")
	inGap := addWakeFoodDayTestMeal(t, store, "gap-created-by-withdrawal", last, "2026-12-05T19:00:00Z")
	expectWakeFoodDayMeals(t, store, first, nil)
	expectWakeFoodDayMeals(t, store, middle, map[string]WakeFoodDayBasis{inGap.ID: WakeFoodDayConfirmedWake})
	expectWakeFoodDayMeals(t, store, last, map[string]WakeFoodDayBasis{overlap.ID: WakeFoodDayRecordedDate})

	if _, err := store.SetFoodDayNight(t.Context(), inventoryOwner, FoodDayNight{Date: middle, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	expectWakeFoodDayMeals(t, store, first, map[string]WakeFoodDayBasis{overlap.ID: WakeFoodDayConfirmedWake})
	expectWakeFoodDayMeals(t, store, middle, nil)
	expectWakeFoodDayMeals(t, store, last, map[string]WakeFoodDayBasis{inGap.ID: WakeFoodDayRecordedDate})
}

func confirmWakeNight(t *testing.T, store *Store, date, start, wake string) {
	t.Helper()
	_, err := store.SetFoodDayNight(t.Context(), inventoryOwner, FoodDayNight{
		Date: date, StartsAt: new(foodDayTestTime(t, start)), WakesAt: new(foodDayTestTime(t, wake)), TimeZone: new("UTC"),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func addWakeFoodDayTestMeal(t *testing.T, store *Store, name, date, at string) Meal {
	t.Helper()
	input := CreateMeal{Name: name, Date: date, Grams: 100, ProteinMgPer100g: new(4000)}
	if at != "" {
		input.ConsumedAt = new(foodDayTestTime(t, at))
	}
	meal, err := store.Create(t.Context(), inventoryOwner, name, input)
	if err != nil {
		t.Fatal(err)
	}
	return meal
}

func expectWakeFoodDayMeals(t *testing.T, store *Store, date string, want map[string]WakeFoodDayBasis) WakeFoodDayOverview {
	t.Helper()
	result, err := store.ReadWakeFoodDay(t.Context(), inventoryOwner, date)
	if err != nil {
		t.Fatal(err)
	}
	if result.Summary.Date != date || result.Meals == nil || len(result.Meals) != len(want) ||
		result.Summary.MealCount != int64(len(want)) {
		t.Fatalf("%s: wrong meal count or date: %+v, want %v", date, result, want)
	}
	seen := make(map[string]bool)
	for _, meal := range result.Meals {
		if seen[meal.ID] || meal.Basis != want[meal.ID] {
			t.Fatalf("%s: unexpected projected meal %+v, want %v", date, meal, want)
		}
		seen[meal.ID] = true
	}
	return result
}

func TestWakeFoodDayFallbackUsesLocalHalfOpenWindows(t *testing.T) {
	store := openInventoryFixture(t).store
	const first, second = "2026-04-04", "2026-04-05"
	before := addWakeFoodDayTestMeal(t, store, "before-evening-boundary", second, "2026-04-04T22:29:59.999999+03:00")
	at := addWakeFoodDayTestMeal(t, store, "at-evening-boundary", first, "2026-04-04T22:30:00+03:00")
	if _, err := store.SetFoodDayPreferences(t.Context(), inventoryOwner, FoodDayPreferences{
		TimeZone: new("Europe/Moscow"), Bedtime: new("22:30"),
	}); err != nil {
		t.Fatal(err)
	}
	expectWakeFoodDayMeals(t, store, first, map[string]WakeFoodDayBasis{before.ID: WakeFoodDayBedtime})
	expectWakeFoodDayMeals(t, store, second, map[string]WakeFoodDayBasis{at.ID: WakeFoodDayBedtime})
}
