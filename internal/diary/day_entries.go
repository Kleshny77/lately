package diary

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const MaxDayEntriesLimit = 100

var ErrInvalidDayEntriesLimit = errors.New("diary day entries limit must be between 1 and 100")

type DayEntriesPage struct {
	Entries   []Entry
	NextAfter *string
}

type dayQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// DayEntries reads one page in UUID order. The optional cursor is an exclusive position.
func (s *Store) DayEntries(ctx context.Context, account, date string, after *string, limit int) (DayEntriesPage, error) {
	day, cursor, err := parseDayPage(date, after, limit)
	if err != nil {
		return DayEntriesPage{}, err
	}
	return queryDayEntries(ctx, s.db, account, day, cursor, limit)
}

// DayEntriesWithTitle reads a page and its optional date-level title from the same snapshot.
func (s *Store) DayEntriesWithTitle(ctx context.Context, account, date string, after *string, limit int) (DayEntriesPage, *string, error) {
	day, cursor, err := parseDayPage(date, after, limit)
	if err != nil {
		return DayEntriesPage{}, nil, err
	}
	var page DayEntriesPage
	var title *string
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		page, err = queryDayEntries(ctx, tx, account, day, cursor, limit)
		if err != nil {
			return err
		}
		state, err := queryDayTitle(ctx, tx, account, day)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		title = state.Title
		return err
	})
	if err != nil {
		return DayEntriesPage{}, nil, err
	}
	return page, title, nil
}

func parseDayPage(date string, after *string, limit int) (pgtype.Date, pgtype.UUID, error) {
	if limit < 1 || limit > MaxDayEntriesLimit {
		return pgtype.Date{}, pgtype.UUID{}, ErrInvalidDayEntriesLimit
	}
	day, err := parseEntryDate(date)
	if err != nil || after == nil {
		return day, pgtype.UUID{}, err
	}
	cursor, err := parseEntryID(*after)
	return day, cursor, err
}

func queryDayEntries(ctx context.Context, db dayQuerier, account string, day pgtype.Date, cursor pgtype.UUID, limit int) (DayEntriesPage, error) {
	const selectDayEntries = `
		SELECT ` + entryReadFields + ` FROM diary_entries AS entry
		WHERE entry.account_id = $1 AND entry.entry_date = $2`
	query := selectDayEntries + ` ORDER BY entry.id LIMIT $3`
	args := []any{account, day, limit + 1}
	if cursor.Valid {
		query = selectDayEntries + ` AND entry.id > $3 ORDER BY entry.id LIMIT $4`
		args = []any{account, day, cursor, limit + 1}
	}
	rows, err := db.Query(ctx, query, args...)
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
