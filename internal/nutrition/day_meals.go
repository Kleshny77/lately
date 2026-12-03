package nutrition

import "context"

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
	result := DayMeals{Date: date, Meals: []DayMealPortion{}}
	rows, err := s.db.Query(ctx, `
		SELECT meals.id::text, meals.name, trim_scale(macros.energy_kcal)::text, `+mealProteinContributionsSQL+`
		FROM meals `+mealEnergyJoinSQL+`
		WHERE meals.account_id = $1 AND meals.event_date = $2::text::date AND meals.deleted_at IS NULL
		ORDER BY meals.recorded_at, meals.id`, account, date)
	if err != nil {
		return DayMeals{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var entry DayMealPortion
		var estimatedMin, estimatedMax *int64
		if err := rows.Scan(&entry.ID, &entry.Name, &entry.EnergyKcal, &entry.ProteinMg, &estimatedMin, &estimatedMax); err != nil {
			return DayMeals{}, err
		}
		if entry.ProteinMg == nil {
			entry.EstimatedProteinMg = summaryProteinRange(estimatedMin, estimatedMax)
		}
		result.Meals = append(result.Meals, entry)
	}
	if err := rows.Err(); err != nil {
		return DayMeals{}, err
	}
	return result, nil
}
