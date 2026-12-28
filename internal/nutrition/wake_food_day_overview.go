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
	WakeFoodDayBedtime       WakeFoodDayBasis = "configured_bedtime"
	WakeFoodDayDefault       WakeFoodDayBasis = "default_boundary"
)

type WakeFoodDayOverview struct {
	Summary     WeekDaySummary     `json:"summary"`
	Meals       []WakeFoodDayMeal  `json:"meals"`
	Preferences FoodDayPreferences `json:"preferences"`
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
	day, err := parseFoodDayNightDate(date)
	if err != nil {
		return WakeFoodDayOverview{}, err
	}
	var result WakeFoodDayOverview
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		preferences, fallback, windows, err := readWakeFoodDayInputs(ctx, tx, account)
		if err != nil {
			return err
		}
		ids, projected, err := selectWakeFoodDayMeals(ctx, tx, account, date, day, windows, fallback)
		if err != nil {
			return err
		}
		result, err = buildWakeFoodDayOverview(ctx, tx, account, date, preferences, ids, projected)
		return err
	})
	if err != nil {
		return WakeFoodDayOverview{}, err
	}
	return result, nil
}

func readWakeFoodDayInputs(ctx context.Context, tx pgx.Tx, account string) (FoodDayPreferences, *FoodDayBoundaryRule, []confirmedWakeWindow, error) {
	preferences, err := readFoodDayPreferences(ctx, tx, account)
	if err != nil {
		return FoodDayPreferences{}, nil, nil, err
	}
	fallback, err := preferences.fallbackRule()
	if err != nil {
		return FoodDayPreferences{}, nil, nil, err
	}
	windows, err := readWakeFoodDayWindows(ctx, tx, account)
	return preferences, fallback, windows, err
}

func buildWakeFoodDayOverview(ctx context.Context, tx pgx.Tx, account, date string, preferences FoodDayPreferences,
	ids []pgtype.UUID, projected map[string]WakeFoodDayMeal,
) (WakeFoodDayOverview, error) {
	summary, err := summarizeWakeFoodDay(ctx, tx, account, date, ids)
	if err != nil {
		return WakeFoodDayOverview{}, err
	}
	portions, err := readDayMealPortions(ctx, tx, account, wakeFoodDayMealIDs, ids)
	if err != nil {
		return WakeFoodDayOverview{}, err
	}
	result := WakeFoodDayOverview{
		Summary: summary, Preferences: preferences, Meals: make([]WakeFoodDayMeal, 0, len(portions)),
	}
	for _, portion := range portions {
		meal := projected[portion.ID]
		meal.DayMealPortion = portion
		result.Meals = append(result.Meals, meal)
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

// Match PRIME's freshness limit for a meal whose wake period has no confirmed end.
const maxWakeFoodDayAge = 48 * time.Hour

type confirmedWakeWindow struct {
	previousDate  string
	previous      FoodDayWake
	following     FoodDayWake
	start         time.Time
	from          time.Time
	hasLaterNight bool
}

func readWakeFoodDayWindows(ctx context.Context, db mealRowsQueryer, account string) ([]confirmedWakeWindow, error) {
	rows, err := db.Query(ctx, `SELECT to_char(food_date, 'YYYY-MM-DD'), starts_at, wakes_at,
		food_date < (SELECT max(food_date) FROM food_day_nights WHERE account_id=$1)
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
		var hasLaterNight bool
		if err := rows.Scan(&wake.Date, &start, &wake.At, &hasLaterNight); err != nil {
			return nil, err
		}
		date, err := parseWakeFoodDayDate(wake.Date)
		if err != nil {
			return nil, err
		}
		wake.At, start = wake.At.UTC(), start.UTC()
		window := confirmedWakeWindow{following: wake, start: start, from: start, hasLaterNight: hasLaterNight}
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

// Extend only the latest confirmed wake. Historical gaps, including
// a withdrawn middle night, retain the account's fallback rules.
func openWakeFoodDay(windows []confirmedWakeWindow) (FoodDayWake, time.Time) {
	// A later withdrawn night must not reopen an older wake.
	if len(windows) == 0 || windows[len(windows)-1].hasLaterNight {
		return FoodDayWake{}, time.Time{}
	}
	last := windows[len(windows)-1].following
	for _, earlier := range windows[:len(windows)-1] {
		if !last.At.After(earlier.following.At) {
			return FoodDayWake{}, time.Time{}
		}
	}
	return last, last.At.Add(maxWakeFoodDayAge)
}

func selectWakeFoodDayMeals(ctx context.Context, db mealRowsQueryer, account, date string, day time.Time,
	windows []confirmedWakeWindow, fallback *FoodDayBoundaryRule,
) ([]pgtype.UUID, map[string]WakeFoodDayMeal, error) {
	// Include adjacent nights and meals after a wake whose next night is still unknown. Raw-date
	// candidates retain ties and fallbacks, including meals whose time is far from their raw date.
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
	if wake, until := openWakeFoodDay(windows); wake.Date == date && (upper == nil || until.After(*upper)) {
		upper = new(until)
	}
	var fallbackStart, fallbackEnd *time.Time
	if fallback != nil {
		start, _, err := resolveFoodDayBoundary(day, *fallback)
		if err != nil {
			return nil, nil, err
		}
		end, _, err := resolveFoodDayBoundary(day.AddDate(0, 0, 1), *fallback)
		if err != nil {
			return nil, nil, err
		}
		fallbackStart, fallbackEnd = &start, &end
	}
	rows, err := db.Query(ctx, `SELECT id, to_char(event_date, 'YYYY-MM-DD'), consumed_at
		FROM meals WHERE account_id=$1 AND deleted_at IS NULL
			AND (event_date=$2::text::date OR consumed_at BETWEEN $3::timestamptz AND $4::timestamptz
				OR consumed_at >= $5::timestamptz AND consumed_at < $6::timestamptz)`,
		account, date, lower, upper, fallbackStart, fallbackEnd)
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
		mealDate, basis := projectWakeFoodDayMeal(meal, windows, fallback)
		if mealDate == date {
			ids = append(ids, id)
			projected[id.String()] = WakeFoodDayMeal{RecordedDate: meal.Date, ConsumedAt: meal.ConsumedAt, Basis: basis}
		}
	}
	return ids, projected, rows.Err()
}

func projectWakeFoodDayMeal(meal Meal, windows []confirmedWakeWindow, fallback *FoodDayBoundaryRule) (string, WakeFoodDayBasis) {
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
	if selected != "" {
		return selected, WakeFoodDayConfirmedWake
	}
	if wake, until := openWakeFoodDay(windows); wake.Date != "" && at.After(wake.At) && !at.After(until) {
		return wake.Date, WakeFoodDayConfirmedWake
	}
	return fallbackWakeFoodDayMeal(meal, fallback)
}

func fallbackWakeFoodDayMeal(meal Meal, rule *FoodDayBoundaryRule) (string, WakeFoodDayBasis) {
	if rule == nil {
		return meal.Date, WakeFoodDayRecordedDate
	}
	at := *meal.ConsumedAt
	year, month, dayOfMonth := at.In(rule.Location).Date()
	day := time.Date(year, month, dayOfMonth, 0, 0, 0, 0, time.UTC)
	start, source, err := resolveFoodDayBoundary(day, *rule)
	if err != nil {
		return meal.Date, WakeFoodDayRecordedDate
	}
	resolved := day
	if at.Before(start) {
		resolved = day.AddDate(0, 0, -1)
	} else {
		tomorrow := day.AddDate(0, 0, 1)
		next, _, err := resolveFoodDayBoundary(tomorrow, *rule)
		if err != nil {
			return meal.Date, WakeFoodDayRecordedDate
		}
		if !at.Before(next) {
			resolved = tomorrow
		}
	}
	if resolved.Year() < 1 || resolved.Year() > 9999 {
		return meal.Date, WakeFoodDayRecordedDate
	}
	basis := WakeFoodDayDefault
	if source == FoodDaySourceBedtime {
		basis = WakeFoodDayBedtime
	}
	return resolved.Format(time.DateOnly), basis
}
