package nutrition

import (
	"context"
	"errors"
	"time"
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

// WeekSummary reads seven calendar dates ending on the supplied date.
func (s *Store) WeekSummary(ctx context.Context, account, date string) (WeekSummary, error) {
	end, err := time.Parse(time.DateOnly, date)
	if err != nil || end.Format(time.DateOnly) != date {
		return WeekSummary{}, ErrInvalidWeekDate
	}
	start := end.AddDate(0, 0, 1-nutritionWeekDays)
	if start.Year() < 1 {
		return WeekSummary{}, ErrInvalidWeekDate
	}
	result := WeekSummary{
		From: start.Format(time.DateOnly),
		To:   date,
		Days: make([]WeekDaySummary, 0, nutritionWeekDays),
	}

	// Generate dates independently of the records so empty days retain a place
	// in the result. One statement keeps both metrics on the same meal snapshot.
	// Each pinned composition has at most one row for a nutrient code.
	rows, err := s.db.Query(ctx, `WITH contributions AS (
		SELECT event_date, macros.energy_kcal, `+mealProteinContributionsSQL+`
		FROM meals
		LEFT JOIN LATERAL (
			SELECT portion AS energy_kcal
			FROM (`+mealNutrientPortionsSQL+`) AS nutrient_amounts
			WHERE nutrient_code = 'energy'
		) AS macros ON true
		WHERE meals.account_id = $1 AND meals.deleted_at IS NULL
			AND meals.event_date BETWEEN $2::text::date AND $3::text::date
	), daily AS (
		SELECT event_date, count(*) AS meal_count, count(energy_kcal) AS meals_with_energy,
			trim_scale(sum(energy_kcal))::text AS known_energy_kcal,
			count(*) FILTER (WHERE protein_mg IS NULL AND estimated_min IS NOT NULL AND estimated_max IS NOT NULL)
				AS meals_with_estimated_protein,
			`+proteinSummarySQL+`
		FROM contributions
		GROUP BY event_date
	)
	SELECT to_char(($2::text::date + days.day_offset)::timestamp, 'YYYY-MM-DD'),
		COALESCE(daily.meal_count, 0), COALESCE(daily.meals_with_protein, 0), daily.known_protein_mg,
		daily.estimated_min, daily.estimated_max, daily.total_min, daily.total_max,
		daily.known_energy_kcal, COALESCE(daily.meals_with_energy, 0), COALESCE(daily.meals_with_estimated_protein, 0)
	FROM generate_series(0, $4::integer) AS days(day_offset)
	LEFT JOIN daily ON daily.event_date = $2::text::date + days.day_offset
	ORDER BY days.day_offset`, account, result.From, result.To, nutritionWeekDays-1)
	if err != nil {
		return WeekSummary{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var day WeekDaySummary
		var estimatedMin, estimatedMax, totalMin, totalMax *int64
		if err := rows.Scan(
			&day.Date, &day.MealCount, &day.ProteinCount, &day.KnownProtein,
			&estimatedMin, &estimatedMax, &totalMin, &totalMax,
			&day.KnownEnergyKcal, &day.MealsWithEnergy, &day.EstimatedProteinCount,
		); err != nil {
			return WeekSummary{}, err
		}
		day.EstimatedProteinMg = summaryProteinRange(estimatedMin, estimatedMax)
		day.TotalProteinMg = summaryProteinRange(totalMin, totalMax)
		result.Days = append(result.Days, day)
	}
	if err := rows.Err(); err != nil {
		return WeekSummary{}, err
	}
	return result, nil
}
