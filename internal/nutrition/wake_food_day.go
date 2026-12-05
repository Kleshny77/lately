package nutrition

import (
	"errors"
	"fmt"
	"time"
)

var (
	ErrWakeFoodDayIncomplete    = errors.New("incomplete confirmed wakes or main sleep")
	ErrWakeFoodDayNotMainSleep  = errors.New("food day from wake requires main sleep")
	ErrWakeFoodDayInvalidDate   = errors.New("invalid wake food day date")
	ErrWakeFoodDayInvalidPeriod = errors.New("invalid wake food day period")
	ErrWakeFoodDayMealOutside   = errors.New("meal time is outside the supplied wake food day period")
)

// FoodDayWake is a confirmed wake and its assigned food day label.
type FoodDayWake struct {
	Date string
	At   time.Time
}

// ResolveWakeMealDate assigns a meal to a day labeled by one of two adjacent wakes.
// Inside the main sleep, meals closer to its start belong to the previous day and
// meals closer to its end belong to the following day. Meals at the midpoint or
// without an exact time keep their recorded date.
func ResolveWakeMealDate(meal Meal, previous, following FoodDayWake, sleep FoodDaySleep) (string, error) {
	if _, err := parseWakeFoodDayDate(meal.Date); err != nil {
		return "", err
	}
	if meal.ConsumedAt == nil {
		return meal.Date, nil
	}

	if previous.Date == "" || following.Date == "" || previous.At.IsZero() || following.At.IsZero() {
		return "", ErrWakeFoodDayIncomplete
	}
	previousDate, err := parseWakeFoodDayDate(previous.Date)
	if err != nil {
		return "", err
	}
	followingDate, err := parseWakeFoodDayDate(following.Date)
	if err != nil {
		return "", err
	}
	if !previousDate.AddDate(0, 0, 1).Equal(followingDate) {
		return "", fmt.Errorf("%w: wake dates must be adjacent", ErrWakeFoodDayInvalidPeriod)
	}

	before, after := previous.At.UTC(), following.At.UTC()
	if !before.Before(after) {
		return "", fmt.Errorf("%w: wakes must be chronological", ErrWakeFoodDayInvalidPeriod)
	}
	// A representable wake period keeps each elapsed interval inside it from
	// saturating at the time.Duration bounds.
	if !before.Add(after.Sub(before)).Equal(after) {
		return "", fmt.Errorf("%w: wake separation exceeds duration precision", ErrWakeFoodDayInvalidPeriod)
	}

	eatenAt := meal.ConsumedAt.UTC()
	switch {
	case eatenAt.Before(before) || eatenAt.After(after):
		return "", ErrWakeFoodDayMealOutside
	case eatenAt.Equal(before):
		return previous.Date, nil
	case eatenAt.Equal(after):
		return following.Date, nil
	}

	if sleep.Kind == "" || sleep.StartsAt.IsZero() {
		return "", ErrWakeFoodDayIncomplete
	}
	if sleep.Kind != FoodDayMainSleep {
		return "", ErrWakeFoodDayNotMainSleep
	}
	mainSleepStart := sleep.StartsAt.UTC()
	if mainSleepStart.Before(before) || !mainSleepStart.Before(after) {
		return "", fmt.Errorf("%w: main sleep must start within the wake period", ErrWakeFoodDayInvalidPeriod)
	}
	if eatenAt.Before(mainSleepStart) {
		return previous.Date, nil
	}

	date, _ := resolveMainSleepMealDate(meal.Date, previous.Date, following.Date, eatenAt, mainSleepStart, after)
	return date, nil
}

func resolveMainSleepMealDate(recorded, previous, following string, eatenAt, start, wake time.Time) (date string, confirmed bool) {
	sinceSleepStart, untilWake := eatenAt.Sub(start), wake.Sub(eatenAt)
	switch {
	case sinceSleepStart < untilWake:
		return previous, true
	case sinceSleepStart > untilWake:
		return following, true
	default:
		return recorded, false
	}
}

func parseWakeFoodDayDate(label string) (time.Time, error) {
	date, err := time.Parse(time.DateOnly, label)
	if err != nil || date.Year() < 1 || date.Format(time.DateOnly) != label {
		return time.Time{}, fmt.Errorf("%w: %q", ErrWakeFoodDayInvalidDate, label)
	}
	return date, nil
}
