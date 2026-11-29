package habits

import (
	"context"
	_ "embed"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

const (
	schemaLockID int64 = 7351201906883142
	maxNameRunes       = 160
)

var (
	ErrNotFound        = errors.New("habit not found")
	ErrInvalidName     = errors.New("habit name is invalid")
	ErrInvalidDay      = errors.New("habit day must be a calendar date in YYYY-MM-DD")
	ErrInvalidGoal     = errors.New("habit goal must be a positive number of repetitions per day")
	ErrRetroactiveGoal = errors.New("habit goal date precedes the latest setting")
	ErrInvalidHabitID  = errors.New("habit ID must be a UUID")
	ErrHabitIDReused   = errors.New("habit ID was already used for a different habit")
)

type Habit struct {
	ID   string
	Name string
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

func (s *Store) CreateHabit(ctx context.Context, account, name string) (Habit, error) {
	name, err := habitName(name)
	if err != nil {
		return Habit{}, err
	}
	var habit Habit
	err = s.db.QueryRow(ctx, `
		INSERT INTO habits (account_id, name) VALUES ($1, $2)
		RETURNING id::text, name`, account, name).Scan(&habit.ID, &habit.Name)
	return habit, err
}

// CreateHabitWithID creates a simple habit or returns the original matching habit.
func (s *Store) CreateHabitWithID(ctx context.Context, account, habitID, name string) (Habit, bool, error) {
	id, valid := parseClientHabitID(habitID)
	if !valid {
		return Habit{}, false, ErrInvalidHabitID
	}
	name, err := habitName(name)
	if err != nil {
		return Habit{}, false, err
	}
	var habit Habit
	created := false
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO habits (account_id, id, name) VALUES ($1, $2, $3)
			ON CONFLICT (account_id, id) DO NOTHING
			RETURNING id::text, name`, account, id, name).Scan(&habit.ID, &habit.Name)
		if !errors.Is(err, pgx.ErrNoRows) {
			created = err == nil
			return err
		}
		// Read a fresh snapshot after the INSERT has waited for any concurrent creator.
		err = tx.QueryRow(ctx, `
			SELECT id::text, name FROM habits
			WHERE account_id = $1 AND id = $2 AND compound_from IS NULL`,
			account, id).Scan(&habit.ID, &habit.Name)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && habit.Name != name) {
			return ErrHabitIDReused
		}
		return err
	})
	if err != nil {
		return Habit{}, false, err
	}
	return habit, created, nil
}

func parseClientHabitID(raw string) (pgtype.UUID, bool) {
	var id pgtype.UUID
	err := id.Scan(raw)
	return id, err == nil && id.Valid && strings.EqualFold(id.String(), raw)
}

// SetGoal records the setting from day onward. A nil goal ends the preceding goal.
func (s *Store) SetGoal(ctx context.Context, account, habitID, day string, timesPerDay *int) error {
	id, effectiveDate, err := habitDay(habitID, day)
	if err != nil {
		return err
	}
	if timesPerDay != nil && *timesPerDay <= 0 {
		return ErrInvalidGoal
	}
	return pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var compound bool
		if err := tx.QueryRow(ctx, `
			SELECT compound_from IS NOT NULL FROM habits WHERE account_id = $1 AND id = $2 FOR UPDATE`,
			account, id).Scan(&compound); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if compound {
			return ErrCompoundHabit
		}

		// After a lock wait, this statement sees goal settings committed by the previous writer.
		result, err := tx.Exec(ctx, `
			INSERT INTO habit_daily_goals (account_id, habit_id, effective_date, times_per_day)
			SELECT $1::text, $2::uuid, $3::date, $4::bigint
			WHERE NOT EXISTS (
				SELECT 1 FROM habit_daily_goals
				WHERE account_id = $1 AND habit_id = $2 AND effective_date > $3
			)
			ON CONFLICT (account_id, habit_id, effective_date)
			DO UPDATE SET times_per_day = EXCLUDED.times_per_day`, account, id, effectiveDate, timesPerDay)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return ErrRetroactiveGoal
		}
		return nil
	})
}

const goalForDay = `
	CASE
		WHEN habit.compound_from IS NULL THEN (
			SELECT times_per_day FROM habit_daily_goals
			WHERE account_id = habit.account_id AND habit_id = habit.id AND effective_date <= calendar.day
			ORDER BY effective_date DESC
			LIMIT 1
		)
		WHEN habit.compound_from <= calendar.day THEN (
			SELECT count(*) FROM habit_parts
			WHERE account_id = habit.account_id AND habit_id = habit.id
		)
	END`

// GoalAsOf returns nil when an owned habit has no goal on the requested day.
func (s *Store) GoalAsOf(ctx context.Context, account, habitID, day string) (*int, error) {
	id, asOf, err := habitDay(habitID, day)
	if err != nil {
		return nil, err
	}
	var goal *int
	err = s.db.QueryRow(ctx, `
		SELECT `+goalForDay+`
		FROM habits AS habit
		CROSS JOIN (VALUES ($3::date)) AS calendar(day)
		WHERE habit.account_id = $1 AND habit.id = $2`, account, id, asOf).Scan(&goal)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return goal, err
}

func habitDay(habitID, day string) (pgtype.UUID, pgtype.Date, error) {
	var id pgtype.UUID
	if err := id.Scan(habitID); err != nil || !id.Valid {
		return id, pgtype.Date{}, ErrNotFound
	}
	date, err := calendarDay(day)
	return id, date, err
}

func calendarDay(day string) (pgtype.Date, error) {
	date, err := time.Parse(time.DateOnly, day)
	if err != nil || date.Year() < 1 || date.Format(time.DateOnly) != day {
		return pgtype.Date{}, ErrInvalidDay
	}
	return pgtype.Date{Time: date, Valid: true}, nil
}

func habitName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxNameRunes ||
		strings.ContainsRune(name, 0) {
		return "", ErrInvalidName
	}
	return name, nil
}
