package diary

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

const MaxDayEntriesLimit = 100

var ErrInvalidDayEntriesLimit = errors.New("diary day entries limit must be between 1 and 100")

type DayEntriesPage struct {
	Entries   []Entry
	NextAfter *string
}

// DayEntries reads one page in UUID order. The optional cursor is an exclusive position.
func (s *Store) DayEntries(ctx context.Context, account, date string, after *string, limit int) (DayEntriesPage, error) {
	if limit < 1 || limit > MaxDayEntriesLimit {
		return DayEntriesPage{}, ErrInvalidDayEntriesLimit
	}
	day, err := parseEntryDate(date)
	if err != nil {
		return DayEntriesPage{}, err
	}
	const selectDayEntries = `
		SELECT ` + entryReadFields + ` FROM diary_entries AS entry
		WHERE entry.account_id = $1 AND entry.entry_date = $2`
	query := selectDayEntries + ` ORDER BY entry.id LIMIT $3`
	args := []any{account, day, limit + 1}
	if after != nil {
		cursor, err := parseEntryID(*after)
		if err != nil {
			return DayEntriesPage{}, err
		}
		query = selectDayEntries + ` AND entry.id > $3 ORDER BY entry.id LIMIT $4`
		args = []any{account, day, cursor, limit + 1}
	}
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return DayEntriesPage{}, err
	}
	entries, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Entry, error) {
		return readEntry(row)
	})
	if err != nil {
		return DayEntriesPage{}, err
	}
	var nextAfter *string
	if len(entries) > limit {
		entries = entries[:limit]
		nextAfter = new(entries[limit-1].ID)
	}
	return DayEntriesPage{Entries: entries, NextAfter: nextAfter}, nil
}
