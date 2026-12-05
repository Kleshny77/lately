package nutrition

import "context"

type MealExportEntry struct {
	Meal          Meal
	EnergyKcal    string
	FatG          string
	CarbohydrateG string
}

// Keep the serving calculation numeric through rounding. The CSV formats this
// amount separately, while the weekly summary can sum it without float conversion.
const mealScaledNutrientSQL = `round(n.amount_milli::numeric * meals.grams, 32) / (n.basis_milli::numeric *
			CASE n.unit WHEN 'mg' THEN 1000 WHEN 'ug' THEN 1000000 WHEN 'kj' THEN 4.184 ELSE 1 END)`

// Match the version by account and ID because older meals can lack a product ID.
const mealPinnedMeasuredNutrientsSQL = `
		FROM food_product_composition_versions v
		JOIN food_product_nutrients n ON (n.account_id, n.product_id, n.composition_version_id) = (v.account_id, v.product_id, v.id)
		WHERE (v.account_id, v.id) = (meals.account_id, meals.composition_version_id)
			AND meals.grams > 0 AND meals.prepared_batch_id IS NULL AND meals.household_portion IS NULL
			AND n.amount_milli IS NOT NULL AND n.basis_unit = 'g'
`

const mealNutrientPortionsSQL = `
		SELECT n.nutrient_code, round(` + mealScaledNutrientSQL + `, 6) AS portion
` + mealPinnedMeasuredNutrientsSQL + `
			AND ((n.nutrient_code = 'energy' AND n.unit IN ('kcal', 'kj'))
				OR (n.nutrient_code IN ('fat', 'carbohydrate') AND n.unit IN ('g', 'mg', 'ug')))
		UNION ALL
		SELECT p.nutrient_code, p.portion FROM (` + preparedMealNutrientPortionsSQL + `) p
		WHERE p.nutrient_code IN ('energy', 'fat', 'carbohydrate')
`

func (s *Store) MealsForExport(ctx context.Context, account, from, to string) ([]MealExportEntry, error) {
	// The single statement reads meals and their pinned composition in the same snapshot.
	rows, err := s.db.Query(ctx, `SELECT `+mealColumns+`,
		COALESCE(macros.energy, ''), COALESCE(macros.fat, ''), COALESCE(macros.carbohydrate, '')
		FROM meals
		LEFT JOIN LATERAL (
			SELECT trim_scale(max(portion) FILTER (WHERE nutrient_code = 'energy'))::text AS energy,
				trim_scale(max(portion) FILTER (WHERE nutrient_code = 'fat'))::text AS fat,
				trim_scale(max(portion) FILTER (WHERE nutrient_code = 'carbohydrate'))::text AS carbohydrate
			FROM (`+mealNutrientPortionsSQL+`) AS nutrient_amounts
		) AS macros ON true
		WHERE meals.account_id = $1 AND meals.event_date BETWEEN $2::date AND $3::date AND meals.deleted_at IS NULL
		ORDER BY meals.event_date, meals.recorded_at, meals.id`, account, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []MealExportEntry
	for rows.Next() {
		var entry MealExportEntry
		meal, err := readMeal(rows, &entry.EnergyKcal, &entry.FatG, &entry.CarbohydrateG)
		if err != nil {
			return nil, err
		}
		entry.Meal = meal
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}
