package nutrition

import (
	"errors"
	"testing"
	"time"
)

func TestResolveWakeMealDate(t *testing.T) {
	const previousDate, followingDate = "2026-12-03", "2026-12-04"
	previous := FoodDayWake{Date: previousDate, At: foodDayTestTime(t, "2026-12-03T09:00:00+03:00")}
	following := FoodDayWake{Date: followingDate, At: foodDayTestTime(t, "2026-12-04T08:00:00+03:00")}
	tests := []struct {
		name        string
		eaten       string
		recorded    string
		sleepStarts string
		want        string
	}{
		{"after midnight nearer sleep start", "2026-12-04T00:30:00+03:00", followingDate, "2026-12-03T23:30:00+03:00", previousDate},
		{"early night meal nearer sleep start", "2026-12-03T20:15:00+03:00", followingDate, "2026-12-03T20:00:00+03:00", previousDate},
		{"immediately before main sleep", "2026-12-03T21:59:59.999999+03:00", followingDate, "2026-12-03T22:00:00+03:00", previousDate},
		{"at main sleep start", "2026-12-03T22:00:00+03:00", followingDate, "2026-12-03T22:00:00+03:00", previousDate},
		{"main sleep may start at previous wake", "2026-12-03T22:00:00+03:00", previousDate, "2026-12-03T09:00:00+03:00", followingDate},
		{"sleep midpoint uses recorded date", "2026-12-04T02:00:00+03:00", "2026-12-02", "2026-12-03T20:00:00+03:00", "2026-12-02"},
		{"at previous wake", "2026-12-03T09:00:00+03:00", followingDate, "2026-12-03T20:00:00+03:00", previousDate},
		{"at following wake", "2026-12-04T08:00:00+03:00", previousDate, "2026-12-03T20:00:00+03:00", followingDate},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			eatenAt := foodDayTestTime(t, test.eaten)
			originalAt := eatenAt
			meal := Meal{Date: test.recorded, ConsumedAt: &eatenAt, Grams: 135}
			original := meal
			sleep := FoodDaySleep{Kind: FoodDayMainSleep, StartsAt: foodDayTestTime(t, test.sleepStarts)}
			got, err := ResolveWakeMealDate(meal, previous, following, sleep)
			if err != nil || got != test.want {
				t.Fatalf("food day = %q, %v; want %q", got, err, test.want)
			}
			if meal != original || eatenAt != originalAt {
				t.Fatalf("meal changed: %+v", meal)
			}
		})
	}
}

func TestResolveWakeMealDateUsesBothEndsOfTheSameSleep(t *testing.T) {
	previous := FoodDayWake{Date: "2026-12-03", At: foodDayTestTime(t, "2026-12-03T09:00:00+03:00")}
	following := FoodDayWake{Date: "2026-12-04", At: foodDayTestTime(t, "2026-12-04T07:00:00+03:00")}
	sleep := FoodDaySleep{Kind: FoodDayMainSleep, StartsAt: foodDayTestTime(t, "2026-12-04T02:00:00+03:00")}
	tests := []struct{ eaten, recorded, want string }{
		{"2026-12-04T03:00:00+03:00", following.Date, previous.Date},
		{"2026-12-04T04:30:00+03:00", previous.Date, previous.Date},
		{"2026-12-04T06:00:00+03:00", previous.Date, following.Date},
	}
	for _, test := range tests {
		t.Run(test.eaten, func(t *testing.T) {
			meal := Meal{Date: test.recorded, ConsumedAt: new(foodDayTestTime(t, test.eaten))}
			got, err := ResolveWakeMealDate(meal, previous, following, sleep)
			if err != nil || got != test.want {
				t.Fatalf("food day = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestResolveWakeMealDateWithoutMealTime(t *testing.T) {
	meal := Meal{Date: "2026-12-03", Grams: 135}
	got, err := ResolveWakeMealDate(meal, FoodDayWake{}, FoodDayWake{}, FoodDaySleep{})
	if err != nil || got != meal.Date || meal.ConsumedAt != nil {
		t.Fatalf("food day of date-only meal = %q, %v; meal=%+v", got, err, meal)
	}
}

func TestResolveWakeMealDateAtWakeWithoutSleep(t *testing.T) {
	previous := FoodDayWake{Date: "2026-12-03", At: foodDayTestTime(t, "2026-12-03T09:00:00+03:00")}
	following := FoodDayWake{Date: "2026-12-04", At: foodDayTestTime(t, "2026-12-04T08:00:00+03:00")}
	for _, wake := range []FoodDayWake{previous, following} {
		t.Run(wake.Date, func(t *testing.T) {
			meal := Meal{Date: "2026-12-02", ConsumedAt: new(wake.At.UTC())}
			got, err := ResolveWakeMealDate(meal, previous, following, FoodDaySleep{})
			if err != nil || got != wake.Date {
				t.Fatalf("food day = %q, %v; want %q", got, err, wake.Date)
			}
		})
	}
}

func TestResolveWakeMealDateDuringRepeatedHour(t *testing.T) {
	previous := FoodDayWake{Date: "2026-10-31", At: foodDayTestTime(t, "2026-10-31T12:00:00-04:00")}
	following := FoodDayWake{Date: "2026-11-01", At: foodDayTestTime(t, "2026-11-01T04:00:00-05:00")}
	sleep := FoodDaySleep{Kind: FoodDayMainSleep, StartsAt: foodDayTestTime(t, "2026-10-31T23:00:00-04:00")}
	// With the offset change, the elapsed midpoint is 06:00 UTC, between the two 01:30 moments.
	for _, test := range []struct{ eaten, want string }{
		{"2026-11-01T01:30:00-04:00", previous.Date},
		{"2026-11-01T01:30:00-05:00", following.Date},
	} {
		t.Run(test.eaten, func(t *testing.T) {
			meal := Meal{Date: following.Date, ConsumedAt: new(foodDayTestTime(t, test.eaten))}
			got, err := ResolveWakeMealDate(meal, previous, following, sleep)
			if err != nil || got != test.want {
				t.Fatalf("food day = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestResolveWakeMealDateRejectsUnusableContext(t *testing.T) {
	previous := FoodDayWake{Date: "2026-12-03", At: foodDayTestTime(t, "2026-12-03T09:00:00+03:00")}
	following := FoodDayWake{Date: "2026-12-04", At: foodDayTestTime(t, "2026-12-04T08:00:00+03:00")}
	sleep := FoodDaySleep{Kind: FoodDayMainSleep, StartsAt: foodDayTestTime(t, "2026-12-03T20:00:00+03:00")}
	validMeal := Meal{Date: following.Date, ConsumedAt: new(foodDayTestTime(t, "2026-12-04T01:00:00+03:00"))}
	tests := []struct {
		name                string
		meal                Meal
		previous, following FoodDayWake
		sleep               FoodDaySleep
		want                error
	}{
		{"invalid recorded date", Meal{Date: "2026-02-29"}, previous, following, sleep, ErrWakeFoodDayInvalidDate},
		{"invalid wake label", validMeal, FoodDayWake{Date: "2026-12-3", At: previous.At}, following, sleep, ErrWakeFoodDayInvalidDate},
		{"missing wake", validMeal, previous, FoodDayWake{}, sleep, ErrWakeFoodDayIncomplete},
		{"missing onset", validMeal, previous, following, FoodDaySleep{Kind: FoodDayMainSleep}, ErrWakeFoodDayIncomplete},
		{"nap", validMeal, previous, following, FoodDaySleep{Kind: FoodDayNap, StartsAt: sleep.StartsAt}, ErrWakeFoodDayNotMainSleep},
		{"gap between labels", validMeal, previous, FoodDayWake{Date: "2026-12-05", At: following.At}, sleep, ErrWakeFoodDayInvalidPeriod},
		{"reversed wakes", validMeal, FoodDayWake{Date: previous.Date, At: following.At}, FoodDayWake{Date: following.Date, At: previous.At}, sleep, ErrWakeFoodDayInvalidPeriod},
		{"onset at wake", validMeal, previous, following, FoodDaySleep{Kind: FoodDayMainSleep, StartsAt: following.At}, ErrWakeFoodDayInvalidPeriod},
		{"elapsed duration overflows", validMeal, FoodDayWake{Date: previous.Date, At: previous.At.AddDate(-300, 0, 0)}, following, sleep, ErrWakeFoodDayInvalidPeriod},
		{"before previous wake", Meal{Date: previous.Date, ConsumedAt: new(previous.At.Add(-time.Microsecond))}, previous, following, sleep, ErrWakeFoodDayMealOutside},
		{"after following wake", Meal{Date: following.Date, ConsumedAt: new(following.At.Add(time.Microsecond))}, previous, following, sleep, ErrWakeFoodDayMealOutside},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ResolveWakeMealDate(test.meal, test.previous, test.following, test.sleep)
			if got != "" || !errors.Is(err, test.want) {
				t.Fatalf("food day = %q, %v; want %v", got, err, test.want)
			}
		})
	}
}
