package diary

import (
	"context"
	_ "embed"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

const schemaLockID int64 = 7351201906883143
const entryFields = "id::text, entry_date, transcript, events"
const entryReadFields = `entry.id::text, entry.entry_date, entry.transcript, entry.events || ARRAY(
	SELECT clarification.event FROM diary_entry_clarifications AS clarification
	WHERE clarification.account_id = entry.account_id AND clarification.entry_id = entry.id
	ORDER BY clarification.position
)`

var (
	ErrNotFound      = errors.New("diary entry not found")
	ErrEntryIDReused = errors.New("diary entry ID was already used for different content")
	ErrInvalidID     = errors.New("diary entry ID must be a UUID")
	ErrInvalidDate   = errors.New("diary entry date must be a calendar date in YYYY-MM-DD")
	ErrInvalidText   = errors.New("diary entry text must be valid UTF-8 without NUL")
)

type Entry struct {
	ID         string
	Date       string
	Transcript string
	Events     []string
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

// RecordEntry saves confirmed text and returns the stored entry on an exact retry.
func (s *Store) RecordEntry(ctx context.Context, account string, input Entry) (Entry, bool, error) {
	id, day, err := parseEntryKey(input.ID, input.Date)
	if err != nil {
		return Entry{}, false, err
	}
	if !validPostgresText(input.Transcript) {
		return Entry{}, false, ErrInvalidText
	}
	for _, event := range input.Events {
		if !validPostgresText(event) {
			return Entry{}, false, ErrInvalidText
		}
	}
	if input.Events == nil {
		input.Events = []string{}
	}
	var saved Entry
	var created bool
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var err error
		saved, err = readEntry(tx.QueryRow(ctx, `
			INSERT INTO diary_entries (account_id, id, entry_date, transcript, events)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (account_id, id) DO NOTHING
			RETURNING `+entryFields, account, id, day, input.Transcript, input.Events))
		if !errors.Is(err, pgx.ErrNoRows) {
			created = err == nil
			if created && len(saved.Events) > 0 {
				return refreshDayTitleAfterEvents(ctx, tx, account, day)
			}
			return err
		}
		// Read a fresh snapshot after the INSERT has waited for a concurrent writer.
		saved, err = readEntry(tx.QueryRow(ctx, `
			SELECT `+entryFields+` FROM diary_entries WHERE account_id = $1 AND id = $2`, account, id))
		if err != nil {
			return err
		}
		if saved.Date != input.Date || saved.Transcript != input.Transcript || !slices.Equal(saved.Events, input.Events) {
			return ErrEntryIDReused
		}
		return nil
	})
	if err != nil {
		return Entry{}, false, err
	}
	return saved, created, nil
}

// Entry reads one entry on the requested calendar date for the given owner.
func (s *Store) Entry(ctx context.Context, account, date, rawID string) (Entry, error) {
	id, day, err := parseEntryKey(rawID, date)
	if err != nil {
		return Entry{}, err
	}
	entry, err := readEntry(s.db.QueryRow(ctx, `
		SELECT `+entryReadFields+` FROM diary_entries AS entry
		WHERE entry.account_id = $1 AND entry.id = $2 AND entry.entry_date = $3`, account, id, day))
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, ErrNotFound
	}
	return entry, err
}

func readEntry(row pgx.Row) (Entry, error) {
	var entry Entry
	var day pgtype.Date
	if err := row.Scan(&entry.ID, &day, &entry.Transcript, &entry.Events); err != nil {
		return Entry{}, err
	}
	entry.Date = day.Time.Format(time.DateOnly)
	if entry.Events == nil {
		entry.Events = []string{}
	}
	return entry, nil
}

func parseEntryKey(rawID, date string) (pgtype.UUID, pgtype.Date, error) {
	id, err := parseEntryID(rawID)
	if err != nil {
		return pgtype.UUID{}, pgtype.Date{}, err
	}
	day, err := parseEntryDate(date)
	return id, day, err
}

func parseEntryID(rawID string) (pgtype.UUID, error) {
	var id pgtype.UUID
	if err := id.Scan(rawID); err != nil || !id.Valid || !strings.EqualFold(id.String(), rawID) {
		return pgtype.UUID{}, ErrInvalidID
	}
	return id, nil
}

func parseEntryDate(date string) (pgtype.Date, error) {
	day, err := time.Parse(time.DateOnly, date)
	if err != nil || day.Year() < 1 || day.Format(time.DateOnly) != date {
		return pgtype.Date{}, ErrInvalidDate
	}
	return pgtype.Date{Time: day, Valid: true}, nil
}

func validPostgresText(value string) bool {
	return utf8.ValidString(value) && strings.IndexByte(value, 0) == -1
}
