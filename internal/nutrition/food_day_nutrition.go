package nutrition

import (
	"context"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type FoodDayMissingMeal struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type FoodDayNutrientCoverage struct {
	Known   *string              `json:"known"`
	Missing []FoodDayMissingMeal `json:"missing"`
}

type FoodDayProteinCoverage struct {
	FoodDayNutrientCoverage
	Estimated      *AmountRange         `json:"estimated"`
	EstimatedMeals []FoodDayMissingMeal `json:"estimated_meals"`
}

const FoodDayNutritionMixed WakeFoodDayBasis = "mixed"

type FoodDayNutrition struct {
	Date          string                  `json:"date"`
	Period        WakeFoodDayBasis        `json:"period"`
	PeriodBases   []WakeFoodDayBasis      `json:"period_bases"`
	MealBasis     WakeFoodDayBasis        `json:"meal_basis,omitempty"`
	MealCount     int                     `json:"meal_count"`
	EnergyKcal    FoodDayNutrientCoverage `json:"energy_kcal"`
	ProteinMg     FoodDayProteinCoverage  `json:"protein_mg"`
	FatG          FoodDayNutrientCoverage `json:"fat_g"`
	CarbohydrateG FoodDayNutrientCoverage `json:"carbohydrate_g"`
}

// ReadMealsFoodDayNutrition resolves the live meal IDs and calculates each
// affected food day once in one account snapshot.
func (s *Store) ReadMealsFoodDayNutrition(ctx context.Context, account string, mealIDs []string) ([]FoodDayNutrition, error) {
	ids := make([]pgtype.UUID, 0, len(mealIDs))
	unique := make(map[pgtype.UUID]bool)
	for _, raw := range mealIDs {
		value, ok := canonicalUUID(raw)
		if !ok {
			return nil, ErrNotFound
		}
		var id pgtype.UUID
		if err := id.Scan(value); err != nil {
			return nil, ErrNotFound
		}
		if !unique[id] {
			ids = append(ids, id)
			unique[id] = true
		}
	}
	results := make([]FoodDayNutrition, 0)
	if len(ids) == 0 {
		return results, nil
	}
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		_, fallback, windows, err := readWakeFoodDayInputs(ctx, tx, account)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT to_char(event_date, 'YYYY-MM-DD'), consumed_at
			FROM meals WHERE account_id=$1 AND id=ANY($2::uuid[]) AND deleted_at IS NULL`, account, ids)
		if err != nil {
			return err
		}
		meals, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Meal, error) {
			var meal Meal
			err := row.Scan(&meal.Date, &meal.ConsumedAt)
			return meal, err
		})
		if err != nil {
			return err
		}
		if len(meals) != len(ids) {
			return ErrNotFound
		}
		affected := make(map[string]WakeFoodDayBasis)
		for _, meal := range meals {
			date, basis := projectWakeFoodDayMeal(meal, windows, fallback)
			affected[date] = basis
		}
		dates := make([]string, 0, len(affected))
		for date := range affected {
			dates = append(dates, date)
		}
		sort.Strings(dates)
		for _, date := range dates {
			day, err := parseFoodDayNightDate(date)
			if err != nil {
				return err
			}
			selected, projected, err := selectWakeFoodDayMeals(ctx, tx, account, date, day, windows, fallback)
			if err != nil {
				return err
			}
			result, err := summarizeFoodDayNutrition(ctx, tx, account, date, selected, projected)
			if err != nil {
				return err
			}
			if len(mealIDs) == 1 {
				result.MealBasis = affected[date]
			}
			results = append(results, result)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// ReadWakeFoodDayWithNutrition keeps the original meal overview and the additional
// coverage details on the same account snapshot.
func (s *Store) ReadWakeFoodDayWithNutrition(ctx context.Context, account, date string) (WakeFoodDayOverview, FoodDayNutrition, error) {
	day, err := parseFoodDayNightDate(date)
	if err != nil {
		return WakeFoodDayOverview{}, FoodDayNutrition{}, err
	}
	var overview WakeFoodDayOverview
	var nutrition FoodDayNutrition
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		preferences, fallback, windows, err := readWakeFoodDayInputs(ctx, tx, account)
		if err != nil {
			return err
		}
		ids, projected, err := selectWakeFoodDayMeals(ctx, tx, account, date, day, windows, fallback)
		if err != nil {
			return err
		}
		nutrition, err = summarizeFoodDayNutrition(ctx, tx, account, date, ids, projected)
		if err != nil {
			return err
		}
		overview, err = buildWakeFoodDayOverview(ctx, tx, account, date, preferences, ids, projected)
		return err
	})
	if err != nil {
		return WakeFoodDayOverview{}, FoodDayNutrition{}, err
	}
	return overview, nutrition, nil
}

func summarizeFoodDayNutrition(ctx context.Context, tx pgx.Tx, account, date string, ids []pgtype.UUID,
	projected map[string]WakeFoodDayMeal,
) (FoodDayNutrition, error) {
	result := FoodDayNutrition{Date: date}
	result.Period, result.PeriodBases = foodDayNutritionPeriod(projected)
	var estimatedMin, estimatedMax *int64
	err := tx.QueryRow(ctx, foodDayNutritionQuery, account, ids).Scan(
		&result.MealCount, &result.EnergyKcal.Known, &result.ProteinMg.Known,
		&result.FatG.Known, &result.CarbohydrateG.Known, &estimatedMin, &estimatedMax,
		&result.EnergyKcal.Missing, &result.ProteinMg.Missing,
		&result.FatG.Missing, &result.CarbohydrateG.Missing, &result.ProteinMg.EstimatedMeals)
	if err != nil {
		return FoodDayNutrition{}, err
	}
	result.ProteinMg.Estimated = summaryProteinRange(estimatedMin, estimatedMax)
	return result, nil
}

func foodDayNutritionPeriod(projected map[string]WakeFoodDayMeal) (WakeFoodDayBasis, []WakeFoodDayBasis) {
	present := make(map[WakeFoodDayBasis]bool)
	for _, meal := range projected {
		present[meal.Basis] = true
	}
	bases := make([]WakeFoodDayBasis, 0, len(present))
	for _, basis := range []WakeFoodDayBasis{WakeFoodDayConfirmedWake, WakeFoodDayBedtime, WakeFoodDayDefault, WakeFoodDayRecordedDate} {
		if present[basis] {
			bases = append(bases, basis)
		}
	}
	switch len(bases) {
	case 0:
		return WakeFoodDayRecordedDate, bases
	case 1:
		return bases[0], bases
	default:
		return FoodDayNutritionMixed, bases
	}
}

const foodDayNutritionQuery = `WITH contributions AS (
	SELECT meals.id, meals.name, meals.recorded_at, macros.energy_kcal, macros.fat_g, macros.carbohydrate_g, ` + mealProteinContributionsSQL + `
	FROM meals
	LEFT JOIN LATERAL (
		SELECT max(portion) FILTER (WHERE nutrient_code='energy') AS energy_kcal,
			max(portion) FILTER (WHERE nutrient_code='fat') AS fat_g,
			max(portion) FILTER (WHERE nutrient_code='carbohydrate') AS carbohydrate_g
		FROM (` + mealNutrientPortionsSQL + `) AS nutrient_amounts
	) AS macros ON true
	WHERE meals.account_id=$1 AND meals.deleted_at IS NULL AND ` + wakeFoodDayMealIDs + `
), entries AS (
	SELECT contributions.*, jsonb_build_object('id',id,'name',name) AS meal FROM contributions
)
SELECT count(*), trim_scale(sum(energy_kcal))::text, sum(protein_mg)::text,
	trim_scale(sum(fat_g))::text, trim_scale(sum(carbohydrate_g))::text,
	(sum(estimated_min) FILTER (WHERE protein_mg IS NULL))::bigint,
	(sum(estimated_max) FILTER (WHERE protein_mg IS NULL))::bigint,
	COALESCE(jsonb_agg(meal ORDER BY recorded_at,id) FILTER (WHERE energy_kcal IS NULL), '[]'::jsonb),
	COALESCE(jsonb_agg(meal ORDER BY recorded_at,id) FILTER (WHERE protein_mg IS NULL), '[]'::jsonb),
	COALESCE(jsonb_agg(meal ORDER BY recorded_at,id) FILTER (WHERE fat_g IS NULL), '[]'::jsonb),
	COALESCE(jsonb_agg(meal ORDER BY recorded_at,id) FILTER (WHERE carbohydrate_g IS NULL), '[]'::jsonb),
	COALESCE(jsonb_agg(meal ORDER BY recorded_at,id) FILTER (
		WHERE protein_mg IS NULL AND estimated_min IS NOT NULL AND estimated_max IS NOT NULL), '[]'::jsonb)
FROM entries`
