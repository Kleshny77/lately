package wellbeing

import (
	"context"
	_ "embed"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

const (
	schemaLockID       int64 = 7351201906883145
	entryOrderLockSeed int64 = 7351201906883146
	MaxDayEntriesLimit       = 100
	minRating                = 1
	maxRating                = 10
)

var (
	ErrEntryIDReused = errors.New("wellbeing entry ID was already used for a different date or rating")
	ErrInvalidID     = errors.New("wellbeing entry ID must be a UUID")
	ErrInvalidDate   = errors.New("wellbeing entry date must be a calendar date in YYYY-MM-DD")
	ErrInvalidMood   = errors.New("wellbeing mood must be between 1 and 10")
	ErrInvalidEnergy = errors.New("wellbeing energy must be between 1 and 10")
	ErrMissingRating = errors.New("wellbeing entry requires a mood or energy rating")
	ErrInvalidLimit  = errors.New("wellbeing day entries limit must be between 1 and 100")
	ErrInvalidCursor = errors.New("wellbeing cursor must identify an entry on the requested date")
)

type Entry struct {
	ID     string
	Date   string
	Mood   *int
	Energy *int
}

type DayEntriesPage struct {
	Entries   []Entry
	NextAfter *string
}

type Store struct {
	db *pgxpool.Pool
}

func NewStore(db *pgxpool.Pool) *Store {
	return &Store{db: db}
}

func (s *Store) Migrate(ctx context.Context) error {
	return pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, schemaLockID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
}

const entryFields = "id::text, entry_date, mood, energy"

// RecordEntry returns the existing entry on a retry with the same date and ratings.
func (s *Store) RecordEntry(ctx context.Context, account string, input Entry) (Entry, bool, error) {
	id, err := parseID(input.ID)
	if err != nil {
		return Entry{}, false, err
	}
	day, err := parseDate(input.Date)
	if err != nil {
		return Entry{}, false, err
	}
	switch {
	case input.Mood == nil && input.Energy == nil:
		return Entry{}, false, ErrMissingRating
	case !validRating(input.Mood):
		return Entry{}, false, ErrInvalidMood
	case !validRating(input.Energy):
		return Entry{}, false, ErrInvalidEnergy
	}
	var saved Entry
	var created bool
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// Serialize position allocation through commit for this owner and date so a
		// reader cannot advance past a position that has yet to become visible.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1 || '/' || $2, $3))`,
			account, input.Date, entryOrderLockSeed); err != nil {
			return err
		}
		var err error
		saved, err = readEntry(tx.QueryRow(ctx, `
			INSERT INTO wellbeing_entries (account_id, id, entry_date, mood, energy)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (account_id, id) DO NOTHING
			RETURNING `+entryFields, account, id, day, input.Mood, input.Energy))
		if !errors.Is(err, pgx.ErrNoRows) {
			created = err == nil
			return err
		}
		// A separate statement sees the committed winner after a concurrent insert.
		saved, err = readEntry(tx.QueryRow(ctx, `
			SELECT `+entryFields+` FROM wellbeing_entries WHERE account_id = $1 AND id = $2`, account, id))
		if err != nil {
			return err
		}
		if saved.Date != input.Date || !ratingsEqual(saved.Mood, input.Mood) || !ratingsEqual(saved.Energy, input.Energy) {
			return ErrEntryIDReused
		}
		return nil
	})
	if err != nil {
		return Entry{}, false, err
	}
	return saved, created, nil
}

func (s *Store) DayEntries(ctx context.Context, account, date string, after *string, limit int) (DayEntriesPage, error) {
	day, err := parseDate(date)
	if err != nil {
		return DayEntriesPage{}, err
	}
	if limit < 1 || limit > MaxDayEntriesLimit {
		return DayEntriesPage{}, ErrInvalidLimit
	}
	var position int64
	if after != nil {
		cursor, err := parseID(*after)
		if err != nil {
			return DayEntriesPage{}, ErrInvalidCursor
		}
		err = s.db.QueryRow(ctx, `
			SELECT position FROM wellbeing_entries
			WHERE account_id = $1 AND entry_date = $2 AND id = $3`, account, day, cursor).Scan(&position)
		if errors.Is(err, pgx.ErrNoRows) {
			return DayEntriesPage{}, ErrInvalidCursor
		}
		if err != nil {
			return DayEntriesPage{}, err
		}
	}
	rows, err := s.db.Query(ctx, `
		SELECT `+entryFields+` FROM wellbeing_entries
		WHERE account_id = $1 AND entry_date = $2 AND position > $3
		ORDER BY position LIMIT $4`, account, day, position, limit+1)
	if err != nil {
		return DayEntriesPage{}, err
	}
	entries, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Entry, error) { return readEntry(row) })
	if err != nil {
		return DayEntriesPage{}, err
	}
	if len(entries) <= limit {
		return DayEntriesPage{Entries: entries}, nil
	}
	return DayEntriesPage{Entries: entries[:limit], NextAfter: &entries[limit-1].ID}, nil
}

func readEntry(row pgx.Row) (Entry, error) {
	var entry Entry
	var day pgtype.Date
	if err := row.Scan(&entry.ID, &day, &entry.Mood, &entry.Energy); err != nil {
		return Entry{}, err
	}
	entry.Date = day.Time.Format(time.DateOnly)
	return entry, nil
}

func parseID(raw string) (pgtype.UUID, error) {
	var id pgtype.UUID
	if err := id.Scan(raw); err != nil || !id.Valid || !strings.EqualFold(id.String(), raw) {
		return pgtype.UUID{}, ErrInvalidID
	}
	return id, nil
}

func parseDate(raw string) (pgtype.Date, error) {
	date, err := time.Parse(time.DateOnly, raw)
	if err != nil || date.Year() < 1 || date.Format(time.DateOnly) != raw {
		return pgtype.Date{}, ErrInvalidDate
	}
	return pgtype.Date{Time: date, Valid: true}, nil
}

func validRating(rating *int) bool {
	return rating == nil || (*rating >= minRating && *rating <= maxRating)
}

func ratingsEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
