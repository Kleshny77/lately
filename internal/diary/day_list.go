package diary

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const MaxDayListLimit = 100

var ErrInvalidDayListLimit = errors.New("diary day list limit must be between 1 and 100")

type DayListItem struct {
	Date  string
	Title *string
}

type DayListPage struct {
	Days       []DayListItem
	NextBefore *string
}

// ListDays reads saved dates newest first. The optional date cutoff is exclusive.
func (s *Store) ListDays(ctx context.Context, account string, before *string, limit int) (DayListPage, error) {
	if limit < 1 || limit > MaxDayListLimit {
		return DayListPage{}, ErrInvalidDayListLimit
	}
	args := []any{account, limit + 1}
	cutoff := ""
	if before != nil {
		day, err := parseEntryDate(*before)
		if err != nil {
			return DayListPage{}, err
		}
		cutoff = " AND entry_date < $3"
		args = append(args, day)
	}

	rows, err := s.db.Query(ctx, `
		SELECT selected.entry_date, state.title
		FROM (
			SELECT DISTINCT entry_date FROM diary_entries
			WHERE account_id = $1`+cutoff+`
			ORDER BY entry_date DESC LIMIT $2
		) AS selected
		LEFT JOIN diary_day_titles AS state
			ON state.account_id = $1 AND state.entry_date = selected.entry_date
		ORDER BY selected.entry_date DESC`, args...)
	if err != nil {
		return DayListPage{}, err
	}
	days, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (DayListItem, error) {
		var item DayListItem
		var day pgtype.Date
		if err := row.Scan(&day, &item.Title); err != nil {
			return DayListItem{}, err
		}
		item.Date = day.Time.Format(time.DateOnly)
		return item, nil
	})
	if err != nil {
		return DayListPage{}, err
	}
	var nextBefore *string
	if len(days) > limit {
		days = days[:limit]
		nextBefore = new(days[limit-1].Date)
	}
	return DayListPage{Days: days, NextBefore: nextBefore}, nil
}
