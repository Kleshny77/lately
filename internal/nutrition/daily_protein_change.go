package nutrition

import (
	"context"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
)

type ProteinContribution struct {
	Status  string       `json:"status"`
	RangeMg *AmountRange `json:"range_mg,omitempty"`
}

type DisplayedProteinDelta struct {
	LowerMg int64 `json:"lower_mg"`
	UpperMg int64 `json:"upper_mg"`
}

type MealProteinChange struct {
	MealID         string                 `json:"meal_id"`
	MealName       string                 `json:"meal_name"`
	ChangedAt      time.Time              `json:"changed_at"`
	Reasons        []string               `json:"reasons"`
	Before         ProteinContribution    `json:"before"`
	After          ProteinContribution    `json:"after"`
	DisplayedDelta *DisplayedProteinDelta `json:"displayed_delta,omitempty"`
}

type DailyProteinChange struct {
	CurrentSummary Summary            `json:"current_summary"`
	LatestChange   *MealProteinChange `json:"latest_change,omitempty"`
}

// ExplainDailyProteinChange reads the calendar summary and the latest relevant
// pair of saved meal revisions from a single snapshot.
func (s *Store) ExplainDailyProteinChange(ctx context.Context, account, date string) (DailyProteinChange, error) {
	parsedDate, err := time.Parse(time.DateOnly, date)
	if err != nil || parsedDate.Year() < 1 || parsedDate.Format(time.DateOnly) != date {
		return DailyProteinChange{}, InvalidStockInput{Field: "date"}
	}

	var result DailyProteinChange
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		summary, err := summarizeCalendarMeals(ctx, tx, account, date)
		if err != nil {
			return err
		}
		change, err := latestMealProteinChange(ctx, tx, account, date)
		if err != nil {
			return err
		}
		result = DailyProteinChange{CurrentSummary: summary, LatestChange: change}
		return nil
	})
	return result, err
}

func latestMealProteinChange(ctx context.Context, tx pgx.Tx, account, date string) (*MealProteinChange, error) {
	rows, err := tx.Query(ctx, `SELECT m.id::text, earlier.snapshot, later.snapshot, later.recorded_at
	FROM meals m
	JOIN meal_revisions later ON (later.account_id, later.meal_id) = (m.account_id, m.id)
	JOIN meal_revisions earlier ON (earlier.account_id, earlier.meal_id) = (later.account_id, later.meal_id)
		AND earlier.revision = later.revision - 1
	WHERE m.account_id = $1 AND m.event_date = $2::text::date AND m.deleted_at IS NULL
		AND earlier.snapshot->>'date' = $2 AND later.snapshot->>'date' = $2
		AND (
			earlier.snapshot->>'product_id' IS DISTINCT FROM later.snapshot->>'product_id'
			OR earlier.snapshot->>'composition_version_id' IS DISTINCT FROM later.snapshot->>'composition_version_id'
		)
	ORDER BY later.recorded_at DESC, later.meal_id DESC, later.revision DESC`, account, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// A composition change can leave the display unchanged. Continue in revision
	// order so those transitions cannot hide a prior meaningful contribution.
	for rows.Next() {
		var before, after Meal
		var mealID string
		var changedAt time.Time
		if err := rows.Scan(&mealID, &before, &after, &changedAt); err != nil {
			return nil, err
		}
		if change := explainMealProteinChange(mealID, before, after, changedAt.UTC()); change != nil {
			return change, nil
		}
	}
	return nil, rows.Err()
}

func explainMealProteinChange(mealID string, before, after Meal, changedAt time.Time) *MealProteinChange {
	oldProtein, newProtein := mealProteinContribution(before), mealProteinContribution(after)
	if reflect.DeepEqual(oldProtein, newProtein) {
		return nil
	}

	var reasons []string
	if !reflect.DeepEqual(before.ProductID, after.ProductID) {
		reasons = append(reasons, "product_changed")
	}
	if !reflect.DeepEqual(before.CompositionVersionID, after.CompositionVersionID) {
		reasons = append(reasons, "composition_changed")
	}
	if len(reasons) == 0 {
		return nil
	}
	if before.Grams != after.Grams ||
		!reflect.DeepEqual(savedHouseholdInput(before.HouseholdPortion), savedHouseholdInput(after.HouseholdPortion)) ||
		!reflect.DeepEqual(before.PreparedPortion, after.PreparedPortion) {
		reasons = append(reasons, "portion_changed")
	}

	change := MealProteinChange{
		MealID: mealID, MealName: after.Name, ChangedAt: changedAt, Reasons: reasons, Before: oldProtein, After: newProtein,
	}
	if oldProtein.RangeMg != nil && newProtein.RangeMg != nil {
		change.DisplayedDelta = &DisplayedProteinDelta{
			LowerMg: newProtein.RangeMg.Min - oldProtein.RangeMg.Min,
			UpperMg: newProtein.RangeMg.Max - oldProtein.RangeMg.Max,
		}
	}
	return &change
}

func savedHouseholdInput(portion *HouseholdPortion) *HouseholdPortionInput {
	if portion == nil {
		return nil
	}
	return &portion.HouseholdPortionInput
}

func mealProteinContribution(meal Meal) ProteinContribution {
	if meal.ProteinMg != nil {
		amount := int64(*meal.ProteinMg)
		return ProteinContribution{Status: "known", RangeMg: &AmountRange{Min: amount, Max: amount}}
	}
	if meal.EstimatedProteinMg != nil {
		return ProteinContribution{Status: "estimated", RangeMg: meal.EstimatedProteinMg}
	}
	if meal.HouseholdPortion != nil && meal.HouseholdPortion.EstimatedProteinMg != nil {
		return ProteinContribution{Status: "estimated", RangeMg: meal.HouseholdPortion.EstimatedProteinMg}
	}
	return ProteinContribution{Status: "unknown"}
}
