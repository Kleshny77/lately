package nutrition

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const nutritionLongReportDays = 30

var (
	ErrInvalidReportDate = errors.New("invalid nutrient report end date")
	ErrInvalidReportDays = errors.New("invalid nutrient report length")
)

type NutrientReport struct {
	From string              `json:"from"`
	To   string              `json:"to"`
	Days []NutrientReportDay `json:"days"`
}

type NutrientReportDay struct {
	WeekDaySummary
	Nutrients []NutrientReportAmount `json:"nutrients"`
}

type NutrientReportAmount struct {
	NutrientCode    string `json:"nutrient_code"`
	KnownAmountG    string `json:"known_amount_g"`
	MealsWithAmount int64  `json:"meals_with_amount"`
}

type NutrientReportRead struct {
	JSON     string
	CacheHit bool
}

// NutrientReport reuses JSON only for the current committed meal cursor.
func (s *Store) NutrientReport(ctx context.Context, account, date string, days int) (NutrientReportRead, error) {
	if days != nutritionWeekDays && days != nutritionLongReportDays {
		return NutrientReportRead{}, ErrInvalidReportDays
	}
	from, ok := nutritionWindowStart(date, days)
	if !ok {
		return NutrientReportRead{}, ErrInvalidReportDate
	}

	key := nutrientReportCacheKey{account: account, date: date, days: days}
	cursor, err := readNutrientReportCursor(ctx, s.db, account)
	if err != nil {
		return NutrientReportRead{}, err
	}
	if cursor != nil {
		key.cursor = *cursor
		if report, hit := s.nutrientReportCache.get(key, time.Now()); hit {
			return NutrientReportRead{JSON: report, CacheHit: true}, nil
		}
	}

	report, snapshotCursor, err := s.readNutrientReport(ctx, account, from, date, days)
	if err != nil {
		return NutrientReportRead{}, err
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		return NutrientReportRead{}, err
	}
	data := string(encoded)
	if snapshotCursor != nil {
		key.cursor = *snapshotCursor
		s.nutrientReportCache.put(key, data, time.Now())
	}
	return NutrientReportRead{JSON: data}, nil
}

func readNutrientReportCursor(ctx context.Context, db mealQueryer, account string) (*int64, error) {
	// An absent account still gets an empty report and never populates the cache.
	var cursor *int64
	err := db.QueryRow(ctx, `SELECT (SELECT sync_cursor FROM accounts WHERE id=$1)`, account).Scan(&cursor)
	return cursor, err
}

func (s *Store) readNutrientReport(ctx context.Context, account, from, date string, days int) (NutrientReport, *int64, error) {
	result := NutrientReport{From: from, To: date}
	var cursor *int64
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		// Match the key to both report queries even if a meal changed after the lookup.
		var err error
		cursor, err = readNutrientReportCursor(ctx, tx, account)
		if err != nil {
			return err
		}
		summaries, err := readCalendarNutritionDays(ctx, tx, account, from, date, days)
		if err != nil {
			return err
		}
		nutrientsByDay, err := readCalendarNutrients(ctx, tx, account, from, date)
		if err != nil {
			return err
		}
		result.Days = make([]NutrientReportDay, 0, len(summaries))
		for _, summary := range summaries {
			nutrients := nutrientsByDay[summary.Date]
			if nutrients == nil {
				nutrients = []NutrientReportAmount{}
			}
			result.Days = append(result.Days, NutrientReportDay{WeekDaySummary: summary, Nutrients: nutrients})
		}
		return nil
	})
	if err != nil {
		return NutrientReport{}, nil, err
	}
	return result, cursor, nil
}

func readCalendarNutrients(ctx context.Context, tx pgx.Tx, account, from, to string) (map[string][]NutrientReportAmount, error) {
	// Each pinned composition or active prepared revision contributes at most one value per code per meal.
	// Match CSV precision for fat and carbohydrates and retain finer mass units
	// for nutrients that can occur in tiny amounts.
	rows, err := tx.Query(ctx, `
		SELECT to_char(meals.event_date::timestamp, 'YYYY-MM-DD'), contributions.nutrient_code,
			trim_scale(sum(contributions.portion))::text, count(*)
		FROM meals
		CROSS JOIN LATERAL (
			SELECT n.nutrient_code, round(`+mealScaledNutrientSQL+`,
				CASE WHEN n.nutrient_code IN ('fat', 'carbohydrate') THEN 6 ELSE 12 END) AS portion
			`+mealPinnedMeasuredNutrientsSQL+`
				AND n.nutrient_code NOT IN ('energy', 'protein') AND n.unit IN ('g', 'mg', 'ug')
			UNION ALL
			SELECT p.nutrient_code, p.portion FROM (`+preparedMealNutrientPortionsSQL+`) p
			WHERE p.unit = 'g' AND p.nutrient_code NOT IN ('energy', 'protein')
		) AS contributions
		WHERE meals.account_id = $1 AND meals.deleted_at IS NULL
			AND meals.event_date BETWEEN $2::text::date AND $3::text::date
		GROUP BY meals.event_date, contributions.nutrient_code
		ORDER BY meals.event_date, contributions.nutrient_code COLLATE "C"`, account, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string][]NutrientReportAmount)
	for rows.Next() {
		var date string
		var amount NutrientReportAmount
		if err := rows.Scan(&date, &amount.NutrientCode, &amount.KnownAmountG, &amount.MealsWithAmount); err != nil {
			return nil, err
		}
		result[date] = append(result[date], amount)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
