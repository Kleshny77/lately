package habits

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

const MaxHabitListLimit = 100

var ErrInvalidHabitListLimit = errors.New("habit list limit must be between 1 and 100")

type HabitListEntry struct {
	ID   string
	Name string
	Kind string
}

type HabitListPage struct {
	Habits    []HabitListEntry
	NextAfter *string
}

// ListHabits reads one page of owned habits in UUID order.
func (s *Store) ListHabits(ctx context.Context, account string, after *string, limit int) (HabitListPage, error) {
	if limit < 1 || limit > MaxHabitListLimit {
		return HabitListPage{}, ErrInvalidHabitListLimit
	}
	const selectHabits = `
		SELECT habit.id::text, habit.name,
			CASE WHEN habit.compound_from IS NULL THEN 'simple' ELSE 'compound' END
		FROM habits AS habit
		WHERE habit.account_id = $1`
	query := selectHabits + ` ORDER BY habit.id LIMIT $2`
	args := []any{account, limit + 1}
	if after != nil {
		cursor, valid := parseClientHabitID(*after)
		if !valid {
			return HabitListPage{}, ErrInvalidHabitID
		}
		query = selectHabits + ` AND habit.id > $2 ORDER BY habit.id LIMIT $3`
		args = []any{account, cursor, limit + 1}
	}
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return HabitListPage{}, err
	}
	entries, err := pgx.CollectRows(rows, pgx.RowToStructByPos[HabitListEntry])
	if err != nil {
		return HabitListPage{}, err
	}
	var nextAfter *string
	if len(entries) > limit {
		entries = entries[:limit]
		nextAfter = new(entries[limit-1].ID)
	}
	return HabitListPage{Habits: entries, NextAfter: nextAfter}, nil
}
