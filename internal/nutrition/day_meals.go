package nutrition

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Reuse the export calculation while retaining meals with unknown energy.
const mealEnergyJoinSQL = `LEFT JOIN LATERAL (
	SELECT portion AS energy_kcal
	FROM (` + mealNutrientPortionsSQL + `) AS nutrient_amounts
	WHERE nutrient_code = 'energy'
) AS macros ON true`

type DayMeals struct {
	Date  string           `json:"date"`
	Meals []DayMealPortion `json:"meals"`
}

type DayMealPortion struct {
	ID                 string       `json:"id"`
	Name               string       `json:"name"`
	EnergyKcal         *string      `json:"energy_kcal"`
	ProteinMg          *int64       `json:"protein_mg"`
	EstimatedProteinMg *AmountRange `json:"estimated_protein_mg"`
}

// DayMeals returns the entries that form one calendar day's nutrition summary.
func (s *Store) DayMeals(ctx context.Context, account, date string) (DayMeals, error) {
	portions, err := readDayMealPortions(ctx, s.db, account, "meals.event_date = $2::text::date", date)
	if err != nil {
		return DayMeals{}, err
	}
	return DayMeals{Date: date, Meals: portions}, nil
}

type mealRowsQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func readDayMealPortions(ctx context.Context, db mealRowsQueryer, account, predicate string, args ...any) ([]DayMealPortion, error) {
	result := []DayMealPortion{}
	rows, err := db.Query(ctx, `
		SELECT meals.id::text, meals.name, trim_scale(macros.energy_kcal)::text, `+mealProteinContributionsSQL+`
		FROM meals `+mealEnergyJoinSQL+`
		WHERE meals.account_id = $1 AND meals.deleted_at IS NULL AND `+predicate+`
		ORDER BY meals.recorded_at, meals.id`, append([]any{account}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var entry DayMealPortion
		var estimatedMin, estimatedMax *int64
		if err := rows.Scan(&entry.ID, &entry.Name, &entry.EnergyKcal, &entry.ProteinMg, &estimatedMin, &estimatedMax); err != nil {
			return nil, err
		}
		if entry.ProteinMg == nil {
			entry.EstimatedProteinMg = summaryProteinRange(estimatedMin, estimatedMax)
		}
		result = append(result, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
