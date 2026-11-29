package diary

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var ErrInvalidTitleRevision = errors.New("diary title revision must be nonnegative")

type DayTitleSource string

const (
	DayTitleSourceManual    DayTitleSource = "manual"
	DayTitleSourceAutomatic DayTitleSource = "automatic"
)

type DayTitle struct {
	Revision int64
	Title    *string
	Source   *DayTitleSource
}

// DayTitle reads the owner's current title and revision. Generators must read the revision
// before reading source events, or take both from the same snapshot.
func (s *Store) DayTitle(ctx context.Context, account, date string) (DayTitle, error) {
	day, err := parseEntryDate(date)
	if err != nil {
		return DayTitle{}, err
	}
	return readDayTitle(s.db.QueryRow(ctx, `
		SELECT COALESCE(state.revision, 0), state.title, state.source
		FROM (
			SELECT account_id, entry_date FROM diary_entries
			WHERE account_id = $1 AND entry_date = $2 LIMIT 1
		) AS existing_day
		LEFT JOIN diary_day_titles AS state USING (account_id, entry_date)`, account, day))
}

// SaveManualDayTitle sets the owner's title for a day and advances its revision.
func (s *Store) SaveManualDayTitle(ctx context.Context, account, date, title string) (DayTitle, error) {
	day, err := parseDayTitle(date, title)
	if err != nil {
		return DayTitle{}, err
	}
	var saved DayTitle
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := ensureDayTitle(ctx, tx, account, day); err != nil {
			return err
		}
		var err error
		saved, err = readDayTitle(tx.QueryRow(ctx, `
			UPDATE diary_day_titles SET title = $3, source = 'manual', revision = revision + 1
			WHERE account_id = $1 AND entry_date = $2
			RETURNING revision, title, source`, account, day, title))
		return err
	})
	if err != nil {
		return DayTitle{}, err
	}
	return saved, nil
}

// ApplyAutomaticDayTitle saves a title only if its source revision is still current
// and the owner has not set a manual title.
func (s *Store) ApplyAutomaticDayTitle(ctx context.Context, account, date string, expectedRevision int64, title string) (bool, error) {
	if expectedRevision < 0 {
		return false, ErrInvalidTitleRevision
	}
	day, err := parseDayTitle(date, title)
	if err != nil {
		return false, err
	}
	var applied bool
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := ensureDayTitle(ctx, tx, account, day); err != nil {
			return err
		}
		result, err := tx.Exec(ctx, `
			UPDATE diary_day_titles SET title = $4, source = 'automatic', revision = revision + 1
			WHERE account_id = $1 AND entry_date = $2 AND revision = $3
				AND source IS DISTINCT FROM 'manual'`, account, day, expectedRevision, title)
		if err != nil {
			return err
		}
		applied = result.RowsAffected() == 1
		return nil
	})
	return applied && err == nil, err
}

func parseDayTitle(date, title string) (pgtype.Date, error) {
	day, err := parseEntryDate(date)
	if err == nil && (!validPostgresText(title) || strings.TrimSpace(title) == "") {
		return pgtype.Date{}, ErrInvalidText
	}
	return day, err
}

func readDayTitle(row pgx.Row) (DayTitle, error) {
	var state DayTitle
	var source *string
	err := row.Scan(&state.Revision, &state.Title, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		return DayTitle{}, ErrNotFound
	}
	if err != nil {
		return DayTitle{}, err
	}
	if source != nil {
		state.Source = new(DayTitleSource(*source))
	}
	return state, nil
}

func ensureDayTitle(ctx context.Context, tx pgx.Tx, account string, day pgtype.Date) error {
	// Initialize only an existing day. The following update uses a fresh snapshot
	// if this insert has waited for a concurrent title writer.
	var exists bool
	err := tx.QueryRow(ctx, `
		WITH existing_day AS (
			SELECT account_id, entry_date FROM diary_entries
			WHERE account_id = $1 AND entry_date = $2 LIMIT 1
		), initialized AS (
			INSERT INTO diary_day_titles (account_id, entry_date)
			SELECT account_id, entry_date FROM existing_day
			ON CONFLICT (account_id, entry_date) DO NOTHING
		)
		SELECT EXISTS (SELECT 1 FROM existing_day)`, account, day).Scan(&exists)
	if err == nil && !exists {
		return ErrNotFound
	}
	return err
}

func bumpDayTitleRevision(ctx context.Context, tx pgx.Tx, account string, day pgtype.Date) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO diary_day_titles (account_id, entry_date, revision)
		VALUES ($1, $2, 1)
		ON CONFLICT (account_id, entry_date)
		DO UPDATE SET revision = diary_day_titles.revision + 1`, account, day)
	return err
}
