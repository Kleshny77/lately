package nutrition

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const nutritionWeekDays = 7

var ErrInvalidWeekDate = errors.New("invalid calendar week end date")

type WeekSummary struct {
	From string           `json:"from"`
	To   string           `json:"to"`
	Days []WeekDaySummary `json:"days"`
}

type WeekDaySummary struct {
	Summary
	KnownEnergyKcal       *string `json:"known_energy_kcal"`
	MealsWithEnergy       int64   `json:"meals_with_energy"`
	EstimatedProteinCount int64   `json:"meals_with_estimated_protein"`
}

const energyAndEstimateCoverageSQL = `count(energy_kcal) AS meals_with_energy,
	trim_scale(sum(energy_kcal))::text AS known_energy_kcal,
	count(*) FILTER (WHERE protein_mg IS NULL AND estimated_min IS NOT NULL AND estimated_max IS NOT NULL)
		AS meals_with_estimated_protein`

// WeekSummary reads seven calendar dates ending on the supplied date.
func (s *Store) WeekSummary(ctx context.Context, account, date string) (WeekSummary, error) {
	from, ok := nutritionWindowStart(date, nutritionWeekDays)
	if !ok {
		return WeekSummary{}, ErrInvalidWeekDate
	}
	days, err := readCalendarNutritionDays(ctx, s.db, account, from, date, nutritionWeekDays)
	if err != nil {
		return WeekSummary{}, err
	}
	return WeekSummary{From: from, To: date, Days: days}, nil
}

func nutritionWindowStart(date string, days int) (string, bool) {
	end, err := time.Parse(time.DateOnly, date)
	if err != nil || end.Format(time.DateOnly) != date {
		return "", false
	}
	start := end.AddDate(0, 0, 1-days)
	if start.Year() < 1 {
		return "", false
	}
	return start.Format(time.DateOnly), true
}

func readCalendarNutritionDays(ctx context.Context, db interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, account, from, to string, days int) ([]WeekDaySummary, error) {
	// Generate dates independently of the records so empty days retain a place
	// in the result. One statement keeps both metrics on the same meal snapshot.
	// Each pinned composition has at most one row for a nutrient code.
	rows, err := db.Query(ctx, `WITH contributions AS (
		SELECT event_date, macros.energy_kcal, `+mealProteinContributionsSQL+`
		FROM meals `+mealEnergyJoinSQL+`
		WHERE meals.account_id = $1 AND meals.deleted_at IS NULL
			AND meals.event_date BETWEEN $2::text::date AND $3::text::date
	), daily AS (
		SELECT event_date, count(*) AS meal_count, `+energyAndEstimateCoverageSQL+`, `+proteinSummarySQL+`
		FROM contributions
		GROUP BY event_date
	)
	SELECT to_char(($2::text::date + days.day_offset)::timestamp, 'YYYY-MM-DD'),
		COALESCE(daily.meal_count, 0), COALESCE(daily.meals_with_protein, 0), daily.known_protein_mg,
		daily.estimated_min, daily.estimated_max, daily.total_min, daily.total_max,
		daily.known_energy_kcal, COALESCE(daily.meals_with_energy, 0), COALESCE(daily.meals_with_estimated_protein, 0)
	FROM generate_series(0, $4::integer) AS days(day_offset)
	LEFT JOIN daily ON daily.event_date = $2::text::date + days.day_offset
	ORDER BY days.day_offset`, account, from, to, days-1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]WeekDaySummary, 0, days)
	for rows.Next() {
		var day WeekDaySummary
		var estimatedMin, estimatedMax, totalMin, totalMax *int64
		if err := rows.Scan(
			&day.Date, &day.MealCount, &day.ProteinCount, &day.KnownProtein,
			&estimatedMin, &estimatedMax, &totalMin, &totalMax,
			&day.KnownEnergyKcal, &day.MealsWithEnergy, &day.EstimatedProteinCount,
		); err != nil {
			return nil, err
		}
		day.EstimatedProteinMg = summaryProteinRange(estimatedMin, estimatedMax)
		day.TotalProteinMg = summaryProteinRange(totalMin, totalMax)
		result = append(result, day)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
