package habits

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const maxProgressRangeDays = 366

var ErrInvalidRange = errors.New("habit progress range must contain 1 through 366 days")

type Progress struct {
	CompletedCount int64
	Goal           *int
}

type DatedProgress struct {
	Day string
	Progress
}

const completedCountForDay = `CASE
	WHEN habit.compound_from IS NULL THEN (
		SELECT count(*) FROM habit_completions
		WHERE account_id = habit.account_id AND habit_id = habit.id AND completed_on = calendar.day
	)
	WHEN habit.compound_from <= calendar.day THEN (
		SELECT count(*) FROM habit_part_completions
		WHERE account_id = habit.account_id AND habit_id = habit.id AND completed_on = calendar.day
	)
	ELSE 0
END`

// DailyProgress reads the count and goal for the same calendar day in one statement.
func (s *Store) DailyProgress(ctx context.Context, account, habitID, day string) (Progress, error) {
	days, err := s.ProgressRange(ctx, account, habitID, day, day)
	if err != nil {
		return Progress{}, err
	}
	return days[0].Progress, nil
}

// ProgressRange returns one entry for each calendar day from firstDay through lastDay.
func (s *Store) ProgressRange(ctx context.Context, account, habitID, firstDay, lastDay string) ([]DatedProgress, error) {
	id, first, err := habitDay(habitID, firstDay)
	if err != nil {
		return nil, err
	}
	last, err := calendarDay(lastDay)
	if err != nil {
		return nil, err
	}
	if last.Time.Before(first.Time) || last.Time.After(first.Time.AddDate(0, 0, maxProgressRangeDays-1)) {
		return nil, ErrInvalidRange
	}

	rows, err := s.db.Query(ctx, `
		SELECT calendar.day, `+completedCountForDay+`, `+goalForDay+`
		FROM habits AS habit
		CROSS JOIN (
			SELECT $3::date + day_offset AS day
			FROM generate_series(0, $4::date - $3::date) AS offsets(day_offset)
		) AS calendar
		WHERE habit.account_id = $1 AND habit.id = $2
		ORDER BY calendar.day`, account, id, first, last)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var history []DatedProgress
	for rows.Next() {
		var date pgtype.Date
		var entry DatedProgress
		if err := rows.Scan(&date, &entry.CompletedCount, &entry.Goal); err != nil {
			return nil, err
		}
		entry.Day = date.Time.Format(time.DateOnly)
		history = append(history, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(history) == 0 {
		return nil, ErrNotFound
	}
	return history, nil
}
