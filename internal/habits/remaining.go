package habits

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"
)

type RemainingHabitPart struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type RemainingHabit struct {
	ID             string               `json:"id"`
	Name           string               `json:"name"`
	Kind           string               `json:"kind"`
	RemainingCount int64                `json:"remaining_count"`
	Parts          []RemainingHabitPart `json:"parts"`
}

type RemainingHabitPage struct {
	Date      string           `json:"date"`
	Habits    []RemainingHabit `json:"habits"`
	NextAfter *string          `json:"next_after,omitempty"`
}

// RemainingForDay returns a page of unmet goals and parts from one statement.
func (s *Store) RemainingForDay(ctx context.Context, account, day string, after *string, limit int) (RemainingHabitPage, error) {
	date, err := calendarDay(day)
	if err != nil {
		return RemainingHabitPage{}, err
	}
	if limit < 1 || limit > MaxHabitListLimit {
		return RemainingHabitPage{}, ErrInvalidHabitListLimit
	}
	var cursor pgtype.UUID
	if after != nil {
		var valid bool
		cursor, valid = parseClientHabitID(*after)
		if !valid {
			return RemainingHabitPage{}, ErrInvalidHabitID
		}
	}
	rows, err := s.db.Query(ctx, `
		WITH progress AS (
			SELECT habit.id, habit.name, habit.compound_from,
				`+goalForDay+` AS goal, `+completedCountForDay+` AS completed
			FROM habits AS habit
			CROSS JOIN (VALUES ($2::date)) AS calendar(day)
			WHERE habit.account_id = $1 AND ($3::uuid IS NULL OR habit.id > $3)
		), page AS (
			SELECT id, name, compound_from, goal - completed AS remaining_count
			FROM progress WHERE goal > completed
			ORDER BY id LIMIT $4
		)
		SELECT page.id::text, page.name,
			CASE WHEN page.compound_from IS NULL THEN 'simple' ELSE 'compound' END,
			page.remaining_count, COALESCE((
				SELECT jsonb_agg(jsonb_build_object('id', part.id::text, 'name', part.name) ORDER BY part.position)
				FROM habit_parts AS part
				LEFT JOIN habit_part_completions AS completion
					ON (completion.account_id, completion.habit_id, completion.part_id) = (part.account_id, part.habit_id, part.id)
					AND completion.completed_on = $2
				WHERE page.compound_from IS NOT NULL AND part.account_id = $1 AND part.habit_id = page.id
					AND completion.part_id IS NULL
			), '[]'::jsonb)
		FROM page ORDER BY page.id`, account, date, cursor, limit+1)
	if err != nil {
		return RemainingHabitPage{}, err
	}
	defer rows.Close()

	result := RemainingHabitPage{Date: day, Habits: make([]RemainingHabit, 0, limit)}
	for rows.Next() {
		if len(result.Habits) == limit {
			result.NextAfter = new(result.Habits[limit-1].ID)
			break
		}
		var habit RemainingHabit
		if err := rows.Scan(&habit.ID, &habit.Name, &habit.Kind, &habit.RemainingCount, &habit.Parts); err != nil {
			return RemainingHabitPage{}, err
		}
		result.Habits = append(result.Habits, habit)
	}
	return result, rows.Err()
}
