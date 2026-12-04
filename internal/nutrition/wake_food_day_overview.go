package nutrition

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type WakeFoodDayBasis string

const (
	WakeFoodDayConfirmedWake WakeFoodDayBasis = "confirmed_wake"
	WakeFoodDayRecordedDate  WakeFoodDayBasis = "recorded_date"
)

type WakeFoodDayOverview struct {
	Summary WeekDaySummary    `json:"summary"`
	Meals   []WakeFoodDayMeal `json:"meals"`
}

type WakeFoodDayMeal struct {
	DayMealPortion
	RecordedDate string           `json:"recorded_date"`
	ConsumedAt   *time.Time       `json:"consumed_at"`
	Basis        WakeFoodDayBasis `json:"basis"`
}

const wakeFoodDayMealIDs = "meals.id = ANY($2::uuid[])"

// ReadWakeFoodDay uses one database snapshot for the nights, selected meal IDs, and nutrition.
func (s *Store) ReadWakeFoodDay(ctx context.Context, account, date string) (WakeFoodDayOverview, error) {
	if _, err := parseFoodDayNightDate(date); err != nil {
		return WakeFoodDayOverview{}, err
	}
	var result WakeFoodDayOverview
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		windows, err := readWakeFoodDayWindows(ctx, tx, account)
		if err != nil {
			return err
		}
		ids, projected, err := selectWakeFoodDayMeals(ctx, tx, account, date, windows)
		if err != nil {
			return err
		}
		result.Summary, err = summarizeWakeFoodDay(ctx, tx, account, date, ids)
		if err != nil {
			return err
		}
		portions, err := readDayMealPortions(ctx, tx, account, wakeFoodDayMealIDs, ids)
		if err != nil {
			return err
		}
		result.Meals = make([]WakeFoodDayMeal, 0, len(portions))
		for _, portion := range portions {
			meal := projected[portion.ID]
			meal.DayMealPortion = portion
			result.Meals = append(result.Meals, meal)
		}
		return nil
	})
	if err != nil {
		return WakeFoodDayOverview{}, err
	}
	return result, nil
}

func summarizeWakeFoodDay(ctx context.Context, db mealQueryer, account, date string, ids []pgtype.UUID) (WeekDaySummary, error) {
	result := WeekDaySummary{Summary: Summary{Date: date}}
	var estimatedMin, estimatedMax, totalMin, totalMax *int64
	err := db.QueryRow(ctx, `WITH contributions AS (
		SELECT macros.energy_kcal, `+mealProteinContributionsSQL+`
		FROM meals `+mealEnergyJoinSQL+`
		WHERE meals.account_id=$1 AND meals.deleted_at IS NULL AND `+wakeFoodDayMealIDs+`
	)
	SELECT count(*), `+proteinSummarySQL+`, `+energyAndEstimateCoverageSQL+` FROM contributions`, account, ids).
		Scan(&result.MealCount, &result.ProteinCount, &result.KnownProtein,
			&estimatedMin, &estimatedMax, &totalMin, &totalMax,
			&result.MealsWithEnergy, &result.KnownEnergyKcal, &result.EstimatedProteinCount)
	if err != nil {
		return WeekDaySummary{}, err
	}
	result.EstimatedProteinMg = summaryProteinRange(estimatedMin, estimatedMax)
	result.TotalProteinMg = summaryProteinRange(totalMin, totalMax)
	return result, nil
}

type confirmedWakeWindow struct {
	previousDate string
	previous     FoodDayWake
	following    FoodDayWake
	start        time.Time
	from         time.Time
}

func readWakeFoodDayWindows(ctx context.Context, db mealRowsQueryer, account string) ([]confirmedWakeWindow, error) {
	rows, err := db.Query(ctx, `SELECT to_char(food_date, 'YYYY-MM-DD'), starts_at, wakes_at
		FROM food_day_nights WHERE account_id=$1 AND wakes_at IS NOT NULL ORDER BY food_date`, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var windows []confirmedWakeWindow
	var last FoodDayWake
	for rows.Next() {
		var wake FoodDayWake
		var start time.Time
		if err := rows.Scan(&wake.Date, &start, &wake.At); err != nil {
			return nil, err
		}
		date, err := parseWakeFoodDayDate(wake.Date)
		if err != nil {
			return nil, err
		}
		wake.At, start = wake.At.UTC(), start.UTC()
		window := confirmedWakeWindow{following: wake, start: start, from: start}
		if previousDay := date.AddDate(0, 0, -1); previousDay.Year() > 0 {
			window.previousDate = previousDay.Format(time.DateOnly)
			if last.Date == window.previousDate && !last.At.After(start) {
				window.previous, window.from = last, last.At
			}
		}
		windows, last = append(windows, window), wake
	}
	return windows, rows.Err()
}

func selectWakeFoodDayMeals(ctx context.Context, db mealRowsQueryer, account, date string, windows []confirmedWakeWindow) (
	[]pgtype.UUID, map[string]WakeFoodDayMeal, error,
) {
	// A resolved meal can reach this date from either adjacent night. Raw-date candidates also
	// include ties and fallbacks, including meals whose actual time lies far from their raw date.
	var lower, upper *time.Time
	for _, window := range windows {
		if window.following.Date == date || window.previousDate == date {
			if lower == nil || window.from.Before(*lower) {
				lower = new(window.from)
			}
			if upper == nil || window.following.At.After(*upper) {
				upper = new(window.following.At)
			}
		}
	}
	rows, err := db.Query(ctx, `SELECT id, to_char(event_date, 'YYYY-MM-DD'), consumed_at
		FROM meals WHERE account_id=$1 AND deleted_at IS NULL
			AND (event_date=$2::text::date OR consumed_at BETWEEN $3::timestamptz AND $4::timestamptz)`,
		account, date, lower, upper)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	ids := []pgtype.UUID{}
	projected := make(map[string]WakeFoodDayMeal)
	for rows.Next() {
		var id pgtype.UUID
		var meal Meal
		if err := rows.Scan(&id, &meal.Date, &meal.ConsumedAt); err != nil {
			return nil, nil, err
		}
		if meal.ConsumedAt != nil {
			meal.ConsumedAt = new(meal.ConsumedAt.UTC())
		}
		mealDate, basis := projectWakeFoodDayMeal(meal, windows)
		if mealDate == date {
			ids = append(ids, id)
			projected[id.String()] = WakeFoodDayMeal{RecordedDate: meal.Date, ConsumedAt: meal.ConsumedAt, Basis: basis}
		}
	}
	return ids, projected, rows.Err()
}

func projectWakeFoodDayMeal(meal Meal, windows []confirmedWakeWindow) (string, WakeFoodDayBasis) {
	if meal.ConsumedAt == nil {
		return meal.Date, WakeFoodDayRecordedDate
	}
	at := *meal.ConsumedAt
	var selected string
	for _, window := range windows {
		if at.Before(window.from) || at.After(window.following.At) ||
			(window.previous.Date != "" && at.Equal(window.previous.At)) {
			continue
		}
		// If two independently confirmed intervals cover the same instant, there is no unique
		// boundary. The excluded opening endpoint is already owned by the earlier wake.
		if selected != "" {
			return meal.Date, WakeFoodDayRecordedDate
		}
		switch {
		case at.Equal(window.following.At):
			selected = window.following.Date
		case at.Before(window.start):
			date, err := ResolveWakeMealDate(meal, window.previous, window.following,
				FoodDaySleep{Kind: FoodDayMainSleep, StartsAt: window.start})
			if err != nil {
				return meal.Date, WakeFoodDayRecordedDate
			}
			selected = date
		default:
			date, confirmed := resolveMainSleepMealDate(meal.Date, window.previousDate, window.following.Date,
				at, window.start, window.following.At)
			if !confirmed || date == "" {
				return meal.Date, WakeFoodDayRecordedDate
			}
			selected = date
		}
	}
	if selected == "" {
		return meal.Date, WakeFoodDayRecordedDate
	}
	return selected, WakeFoodDayConfirmedWake
}
