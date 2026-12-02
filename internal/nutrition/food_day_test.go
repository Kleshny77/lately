package nutrition

import (
	"testing"
	"time"
	_ "time/tzdata"
)

func TestFoodDayBoundaryInLocalTime(t *testing.T) {
	tests := []struct {
		name       string
		date       string
		openZone   string
		closeZone  string
		bedtime    *FoodDayBedtime
		wantStart  string
		wantEnd    string
		wantSource FoodDayBoundarySource
	}{
		{
			name: "default in each boundary zone", date: "2024-04-04",
			openZone: "Europe/Moscow", closeZone: "Asia/Shanghai",
			wantStart: "2024-04-04T00:00:00Z", wantEnd: "2024-04-04T19:00:00Z", wantSource: FoodDaySourceDefault,
		},
		{
			name: "usual time after midnight", date: "2024-04-04",
			openZone: "Europe/Moscow", closeZone: "Europe/Moscow", bedtime: &FoodDayBedtime{Hour: 1, Minute: 30},
			wantStart: "2024-04-03T22:30:00Z", wantEnd: "2024-04-04T22:30:00Z", wantSource: FoodDaySourceBedtime,
		},
		{
			name: "usual time on preceding evening", date: "2024-04-04",
			openZone: "Europe/Moscow", closeZone: "Europe/Moscow", bedtime: &FoodDayBedtime{Hour: 23},
			wantStart: "2024-04-03T20:00:00Z", wantEnd: "2024-04-04T20:00:00Z", wantSource: FoodDaySourceBedtime,
		},
		{
			name: "skipped hour", date: "2024-03-10",
			openZone: "America/New_York", closeZone: "America/New_York", bedtime: &FoodDayBedtime{Hour: 2, Minute: 15},
			wantStart: "2024-03-10T07:00:00Z", wantEnd: "2024-03-11T06:15:00Z", wantSource: FoodDaySourceBedtime,
		},
		{
			name: "first occurrence in repeated hour", date: "2024-11-03",
			openZone: "America/New_York", closeZone: "America/New_York", bedtime: &FoodDayBedtime{Hour: 1, Minute: 30},
			wantStart: "2024-11-03T05:30:00Z", wantEnd: "2024-11-04T06:30:00Z", wantSource: FoodDaySourceBedtime,
		},
		{
			name: "half-hour spring shift", date: "2024-10-06",
			openZone: "Australia/Lord_Howe", closeZone: "Australia/Lord_Howe", bedtime: &FoodDayBedtime{Hour: 2, Minute: 5},
			wantStart: "2024-10-05T15:30:00Z", wantEnd: "2024-10-06T15:05:00Z", wantSource: FoodDaySourceBedtime,
		},
		{
			name: "year boundary with extrapolated time zone", date: "2096-12-31",
			openZone: "America/New_York", closeZone: "America/New_York",
			wantStart: "2096-12-31T08:00:00Z", wantEnd: "2097-01-01T08:00:00Z", wantSource: FoodDaySourceDefault,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			start := FoodDayBoundaryRule{Location: foodDayTestZone(t, test.openZone), Bedtime: test.bedtime}
			end := FoodDayBoundaryRule{Location: foodDayTestZone(t, test.closeZone), Bedtime: test.bedtime}
			got, err := ResolveFoodDayWindow(test.date, start, end)
			if err != nil || !got.Start.Equal(foodDayTestTime(t, test.wantStart)) ||
				!got.End.Equal(foodDayTestTime(t, test.wantEnd)) ||
				got.StartSource != test.wantSource || got.EndSource != test.wantSource {
				t.Fatalf("window = %+v, %v; want %s to %s (%v)", got, err, test.wantStart, test.wantEnd, test.wantSource)
			}
		})
	}
}

func TestFoodDayUsesMainSleepAndIgnoresNap(t *testing.T) {
	schedule := FoodDayBoundaryRule{
		Location: foodDayTestZone(t, "Europe/Moscow"),
		Bedtime:  &FoodDayBedtime{Hour: 2, Minute: 30},
	}
	mainSleep := schedule
	mainSleep.Sleep = &FoodDaySleep{Kind: FoodDayMainSleep, StartsAt: foodDayTestTime(t, "2024-04-04T13:15:00+03:00")}
	nap := schedule
	nap.Sleep = &FoodDaySleep{Kind: FoodDayNap, StartsAt: foodDayTestTime(t, "2024-04-04T17:00:00+03:00")}

	window, err := ResolveFoodDayWindow("2024-04-04", mainSleep, nap)
	if err != nil || !window.Start.Equal(mainSleep.Sleep.StartsAt) || window.StartSource != FoodDaySourceMainSleep ||
		!window.End.Equal(foodDayTestTime(t, "2024-04-05T02:30:00+03:00")) || window.EndSource != FoodDaySourceBedtime {
		t.Fatalf("unexpected window with main sleep and nap: %+v, %v", window, err)
	}
	withoutNap, err := ResolveFoodDayWindow("2024-04-04", mainSleep, schedule)
	if err != nil || window != withoutNap {
		t.Fatalf("nap changed boundary: %+v, %v", withoutNap, err)
	}
}

func TestFoodDayRejectsInvalidWindowInputs(t *testing.T) {
	utc := FoodDayBoundaryRule{Location: time.UTC}
	for _, check := range []struct {
		date  string
		start FoodDayBoundaryRule
		end   FoodDayBoundaryRule
	}{
		{"2024-02-30", utc, utc},
		{"2024-04-04", FoodDayBoundaryRule{}, utc},
		{"2024-04-04", utc, FoodDayBoundaryRule{Location: time.UTC, Bedtime: &FoodDayBedtime{Hour: 24}}},
		{"2024-04-04", FoodDayBoundaryRule{Location: time.UTC, Sleep: &FoodDaySleep{Kind: FoodDayMainSleep}}, utc},
		{"2024-04-04", FoodDayBoundaryRule{Location: time.UTC, Sleep: &FoodDaySleep{
			Kind: FoodDayMainSleep, StartsAt: foodDayTestTime(t, "2024-04-05T03:00:00Z"),
		}}, utc},
	} {
		if got, err := ResolveFoodDayWindow(check.date, check.start, check.end); err == nil {
			t.Errorf("expected invalid window for %s: %+v", check.date, got)
		}
	}
}

func TestFoodDaySummaryRegroupsMealsWithoutRewritingHistory(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	const previous, next = "2024-04-03", "2024-04-04"
	add := func(account, name, date, timestamp string, protein int) Meal {
		t.Helper()
		var consumedAt *time.Time
		if timestamp != "" {
			at := foodDayTestTime(t, timestamp)
			consumedAt = &at
		}
		meal, err := f.store.Create(ctx, account, name, CreateMeal{
			Name: name, Date: date, Grams: 100, ProteinMgPer100g: &protein, ConsumedAt: consumedAt,
		})
		if err != nil {
			t.Fatal(err)
		}
		return meal
	}
	add(inventoryOwner, "opening", previous, "2024-04-03T03:00:00+03:00", 3000)
	add(inventoryOwner, "before-shift", next, "2024-04-04T00:44:59.999999+03:00", 2000)
	add(inventoryOwner, "on-shift", next, "2024-04-04T00:45:00+03:00", 4000)
	add(inventoryOwner, "one-at-night", next, "2024-04-04T01:00:00+03:00", 7000)
	add(inventoryOwner, "on-default", next, "2024-04-04T03:00:00+03:00", 11000)
	add(inventoryOwner, "after-both-days", "2024-04-05", "2024-04-05T03:00:00+03:00", 12000)
	add(inventoryOwner, "date-only", next, "", 13000)
	add("other-owner", "foreign-meal", next, "2024-04-04T01:00:00+03:00", 66000)
	deleted := add(inventoryOwner, "deleted-meal", previous, "2024-04-03T10:00:00+03:00", 55000)
	if err := f.store.Delete(ctx, inventoryOwner, "delete-timed", deleted.ID, deleted.Revision); err != nil {
		t.Fatal(err)
	}
	purchase := foodDayTestTime(t, "2024-04-03T08:00:00+03:00")
	receipt := f.receipt(inventoryOwner, "Stock fixture", "piece", 3000, purchase)
	f.spend(f.receive(inventoryOwner, receipt, purchase), "food-day-existing-stock-change", 1000)
	before := snapshotRecoveryRehearsal(t, f.pool)

	fallback := FoodDayBoundaryRule{Location: foodDayTestZone(t, "Europe/Moscow")}
	read := func(day string, start, end FoodDayBoundaryRule, count, total int64) FoodDayWindow {
		t.Helper()
		window, result, err := f.store.FoodDaySummary(ctx, inventoryOwner, day, start, end)
		if err != nil || result.Date != day || result.MealCount != count || result.ProteinCount != count ||
			result.KnownProtein == nil || *result.KnownProtein != total {
			t.Fatalf("food-day summary = %+v, %v; want %d meals, %d mg", result, err, count, total)
		}
		return window
	}
	originalPrevious := read(previous, fallback, fallback, 4, 16000)
	originalNext := read(next, fallback, fallback, 1, 11000)
	if !originalPrevious.End.Equal(originalNext.Start) {
		t.Fatal("fallback windows do not meet at the same instant")
	}

	confirmed := fallback
	confirmed.Sleep = &FoodDaySleep{Kind: FoodDayMainSleep, StartsAt: foodDayTestTime(t, "2024-04-04T00:45:00+03:00")}
	updatedPrevious := read(previous, fallback, confirmed, 2, 5000)
	updatedNext := read(next, confirmed, fallback, 3, 22000)
	if !updatedPrevious.End.Equal(updatedNext.Start) || updatedNext.StartSource != FoodDaySourceMainSleep {
		t.Fatal("late sleep did not move the common boundary")
	}
	if repeated := read(next, confirmed, fallback, 3, 22000); repeated != updatedNext {
		t.Fatal("repeat changed the window")
	}

	// A stored meal at 00:45 is strictly before a boundary one nanosecond later.
	confirmed.Sleep = &FoodDaySleep{Kind: FoodDayMainSleep, StartsAt: confirmed.Sleep.StartsAt.Add(time.Nanosecond)}
	read(previous, fallback, confirmed, 3, 9000)
	read(next, confirmed, fallback, 2, 18000)

	calendar, err := f.store.Summary(ctx, inventoryOwner, next)
	if err != nil || calendar.MealCount != 5 || calendar.KnownProtein == nil || *calendar.KnownProtein != 37000 {
		t.Fatalf("calendar summary changed: %+v, %v", calendar, err)
	}
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, f.pool))
}

func foodDayTestZone(t *testing.T, name string) *time.Location {
	t.Helper()
	zone, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return zone
}

func foodDayTestTime(t *testing.T, raw string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t.Fatal(err)
	}
	return at
}
