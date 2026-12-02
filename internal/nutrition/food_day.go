package nutrition

import (
	"context"
	"errors"
	"fmt"
	"time"
)

type FoodDaySleepKind string

const (
	FoodDayMainSleep FoodDaySleepKind = "main_sleep"
	FoodDayNap       FoodDaySleepKind = "nap"
)

type FoodDayBoundarySource string

const (
	FoodDaySourceMainSleep FoodDayBoundarySource = "main_sleep"
	FoodDaySourceBedtime   FoodDayBoundarySource = "bedtime"
	FoodDaySourceDefault   FoodDayBoundarySource = "default"
)

type FoodDayBedtime struct {
	Hour   int
	Minute int
}

type FoodDaySleep struct {
	Kind     FoodDaySleepKind
	StartsAt time.Time
}

type FoodDayBoundaryRule struct {
	Location *time.Location
	Bedtime  *FoodDayBedtime
	Sleep    *FoodDaySleep
}

type FoodDayWindow struct {
	Start       time.Time
	End         time.Time
	StartSource FoodDayBoundarySource
	EndSource   FoodDayBoundarySource
}

// ResolveFoodDayWindow resolves the opening and closing of the named food day.
// The start is included and the end opens the next food day.
func ResolveFoodDayWindow(date string, start, end FoodDayBoundaryRule) (FoodDayWindow, error) {
	day, err := parseFoodDayDate(date)
	if err != nil {
		return FoodDayWindow{}, err
	}
	startAt, startSource, err := resolveFoodDayBoundary(day, start)
	if err != nil {
		return FoodDayWindow{}, fmt.Errorf("opening food day: %w", err)
	}
	endAt, endSource, err := resolveFoodDayBoundary(day.AddDate(0, 0, 1), end)
	if err != nil {
		return FoodDayWindow{}, fmt.Errorf("closing food day: %w", err)
	}
	if !startAt.Before(endAt) {
		return FoodDayWindow{}, ErrFoodDayBoundaryOrder
	}
	return FoodDayWindow{Start: startAt.UTC(), End: endAt.UTC(), StartSource: startSource, EndSource: endSource}, nil
}

func resolveFoodDayBoundary(day time.Time, rule FoodDayBoundaryRule) (time.Time, FoodDayBoundarySource, error) {
	if rule.Location == nil {
		return time.Time{}, "", errors.New("food day boundary requires a time zone")
	}

	bedtime, source := FoodDayBedtime{Hour: 3}, FoodDaySourceDefault
	if rule.Bedtime != nil {
		bedtime, source = *rule.Bedtime, FoodDaySourceBedtime
		if bedtime.Hour < 0 || bedtime.Hour > 23 || bedtime.Minute < 0 || bedtime.Minute > 59 {
			return time.Time{}, "", errors.New("invalid food day bedtime")
		}
	}

	if rule.Sleep != nil {
		switch rule.Sleep.Kind {
		case FoodDayMainSleep:
			if rule.Sleep.StartsAt.IsZero() {
				return time.Time{}, "", errors.New("main sleep requires a start time")
			}
			return rule.Sleep.StartsAt, FoodDaySourceMainSleep, nil
		case FoodDayNap:
			// A nap is separate from the overnight boundary.
		default:
			return time.Time{}, "", errors.New("invalid food day sleep kind")
		}
	}

	// The evening bedtime opens the day labeled with the following date.
	if bedtime.Hour >= 12 {
		day = day.AddDate(0, 0, -1)
	}
	return foodDayWallTime(day, bedtime, rule.Location), source, nil
}

func foodDayWallTime(day time.Time, bedtime FoodDayBedtime, location *time.Location) time.Time {
	year, month, dayOfMonth := day.Date()
	wall := time.Date(year, month, dayOfMonth, bedtime.Hour, bedtime.Minute, 0, 0, time.UTC)
	guess := time.Date(year, month, dayOfMonth, bedtime.Hour, bedtime.Minute, 0, 0, location)
	// Walk zone intervals in chronological order across even a full-day clock change.
	// Go's initial estimate may lie on either side of a repeated or missing local time.
	for intervalStart := guess.Add(-48 * time.Hour); ; {
		_, offsetSeconds := intervalStart.Zone()
		exact := wall.Add(-time.Duration(offsetSeconds) * time.Second)
		if exact.Before(intervalStart) {
			return intervalStart
		}
		_, intervalEnd := intervalStart.ZoneBounds()
		if !intervalEnd.IsZero() && !intervalEnd.After(intervalStart) {
			// Inferred DST rules can report December 31 as the end of a UTC leap year.
			intervalEnd = time.Date(intervalStart.UTC().Year()+1, time.January, 1, 0, 0, 0, 0, time.UTC).In(location)
		}
		if intervalEnd.IsZero() || exact.Before(intervalEnd) {
			return exact
		}
		intervalStart = intervalEnd
	}
}

// FoodDaySummary reads a derived total without changing the meals or their calendar dates.
func (s *Store) FoodDaySummary(ctx context.Context, account, date string, start, end FoodDayBoundaryRule) (FoodDayWindow, Summary, error) {
	return summarizeFoodDay(ctx, s.db, account, date, start, end)
}

func summarizeFoodDay(ctx context.Context, db queryRower, account, date string, start, end FoodDayBoundaryRule) (FoodDayWindow, Summary, error) {
	window, err := ResolveFoodDayWindow(date, start, end)
	if err != nil {
		return FoodDayWindow{}, Summary{}, err
	}
	summary, err := summarizeMeals(ctx, db, account, date, "consumed_at >= $2 AND consumed_at < $3",
		ceilMealTimestamp(window.Start), ceilMealTimestamp(window.End))
	return window, summary, err
}

// Round both bounds up because PostgreSQL stores meals at microsecond precision.
// This gives the same membership as comparing each stored meal to the exact bounds.
func ceilMealTimestamp(at time.Time) time.Time {
	floor := at.Truncate(time.Microsecond)
	if floor.Before(at) {
		return floor.Add(time.Microsecond)
	}
	return floor
}
