package nutrition

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const repeatMealCandidateLimit = 20

var ErrRepeatWeighedMealRequired = errors.New("repeating a meal requires a weighed source meal")

type RepeatMealCandidate struct {
	MealID     string     `json:"meal_id"`
	Name       string     `json:"name"`
	Grams      int        `json:"grams"`
	Revision   int64      `json:"revision"`
	RecordedAt time.Time  `json:"recorded_at"`
	ConsumedAt *time.Time `json:"consumed_at,omitempty"`
}

type RepeatMealCandidates struct {
	Date      string                `json:"date"`
	Meals     []RepeatMealCandidate `json:"meals"`
	Truncated bool                  `json:"truncated"`
}

type RepeatMeal struct {
	SourceRevision int64  `json:"source_revision"`
	Date           string `json:"date"`
	Grams          *int   `json:"grams,omitempty"`
}

func validRepeatMealDate(raw string) bool {
	date, err := time.Parse(time.DateOnly, raw)
	return err == nil && date.Year() > 0 && date.Format(time.DateOnly) == raw
}

func (s *Store) ListMealsForDate(ctx context.Context, account, date string) (RepeatMealCandidates, error) {
	if !validRepeatMealDate(date) {
		return RepeatMealCandidates{}, InvalidStockInput{Field: "date"}
	}
	// Read one extra row to distinguish a complete list from a bounded preview.
	rows, err := s.db.Query(ctx, `SELECT id::text, name, grams, revision, recorded_at, consumed_at
		FROM meals
		WHERE account_id = $1 AND event_date = $2::text::date AND deleted_at IS NULL
			AND grams IS NOT NULL AND prepared_batch_id IS NULL AND household_portion IS NULL
		ORDER BY recorded_at, id LIMIT $3`, account, date, repeatMealCandidateLimit+1)
	if err != nil {
		return RepeatMealCandidates{}, err
	}
	defer rows.Close()

	result := RepeatMealCandidates{Date: date, Meals: make([]RepeatMealCandidate, 0, repeatMealCandidateLimit)}
	for rows.Next() {
		if len(result.Meals) == repeatMealCandidateLimit {
			result.Truncated = true
			break
		}
		var meal RepeatMealCandidate
		if err := rows.Scan(&meal.MealID, &meal.Name, &meal.Grams, &meal.Revision, &meal.RecordedAt, &meal.ConsumedAt); err != nil {
			return RepeatMealCandidates{}, err
		}
		meal.RecordedAt = meal.RecordedAt.UTC()
		if meal.ConsumedAt != nil {
			meal.ConsumedAt = new(meal.ConsumedAt.UTC())
		}
		result.Meals = append(result.Meals, meal)
	}
	return result, rows.Err()
}

func (s *Store) RepeatMeal(ctx context.Context, account, operation, sourceID string, input RepeatMeal) (Meal, error) {
	id, ok := canonicalUUID(sourceID)
	if !ok {
		return Meal{}, ErrNotFound
	}
	switch {
	case input.SourceRevision < 1:
		return Meal{}, InvalidStockInput{Field: "source_revision"}
	case !validRepeatMealDate(input.Date):
		return Meal{}, InvalidStockInput{Field: "date"}
	case input.Grams != nil && (*input.Grams < 1 || *input.Grams > 100_000):
		return Meal{}, InvalidStockInput{Field: "grams"}
	}

	return s.apply(ctx, account, operation, "repeat_meal/"+id, input, syncUpsert, func(tx pgx.Tx) (Meal, error) {
		source, err := readMeal(tx.QueryRow(ctx, `SELECT `+mealColumns+` FROM meals
			WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL`, account, id))
		if err != nil {
			return Meal{}, err
		}
		if source.Revision != input.SourceRevision {
			return Meal{}, VersionConflict{Current: source}
		}
		if source.Grams == 0 || source.HouseholdPortion != nil || source.PreparedPortion != nil {
			return Meal{}, ErrRepeatWeighedMealRequired
		}

		lot, err := mealSourceLot(ctx, tx, account, source.ID)
		if err != nil {
			return Meal{}, err
		}
		if lot != nil {
			return Meal{}, ErrStockProductMismatch
		}
		grams := source.Grams
		if input.Grams != nil {
			grams = *input.Grams
		}
		// Copy the pinned nutrition fields under the account write lock. Resolving
		// the product again could select a different composition from the preview.
		return readMeal(tx.QueryRow(ctx, `INSERT INTO meals
			(account_id, name, event_date, grams, product_id, composition_version_id,
				protein_mg_per_100g, protein_estimate_mg_per_100g, protein_estimate_source_url)
			SELECT account_id, name, $3::text::date, $4, product_id, composition_version_id,
				protein_mg_per_100g, protein_estimate_mg_per_100g, protein_estimate_source_url
			FROM meals WHERE account_id = $1 AND id = $2 AND deleted_at IS NULL
			RETURNING `+mealColumns, account, id, input.Date, grams))
	})
}
