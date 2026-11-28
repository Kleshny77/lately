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
	ErrInvalidDay      = errors.New("habit goal day must be a calendar date in YYYY-MM-DD")
	ErrInvalidGoal     = errors.New("habit goal must be a positive number of repetitions per day")
	ErrRetroactiveGoal = errors.New("habit goal date precedes the latest setting")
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
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxNameRunes ||
		strings.ContainsRune(name, 0) {
		return Habit{}, ErrInvalidName
	}
	var habit Habit
	err := s.db.QueryRow(ctx, `
		INSERT INTO habits (account_id, name) VALUES ($1, $2)
		RETURNING id::text, name`, account, name).Scan(&habit.ID, &habit.Name)
	return habit, err
}

// SetGoal records the setting from day onward. A nil goal ends the preceding goal.
func (s *Store) SetGoal(ctx context.Context, account, habitID, day string, timesPerDay *int) error {
	id, effectiveDate, err := goalPosition(habitID, day)
	if err != nil {
		return err
	}
	if timesPerDay != nil && *timesPerDay <= 0 {
		return ErrInvalidGoal
	}
	return pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var owned bool
		if err := tx.QueryRow(ctx, `
			SELECT true FROM habits WHERE account_id = $1 AND id = $2 FOR UPDATE`, account, id).Scan(&owned); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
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

// GoalAsOf returns nil when an owned habit has no goal on the requested day.
func (s *Store) GoalAsOf(ctx context.Context, account, habitID, day string) (*int, error) {
	id, asOf, err := goalPosition(habitID, day)
	if err != nil {
		return nil, err
	}
	var goal *int
	err = s.db.QueryRow(ctx, `
		SELECT goal.times_per_day
		FROM habits AS habit
		LEFT JOIN LATERAL (
			SELECT times_per_day FROM habit_daily_goals
			WHERE account_id = habit.account_id AND habit_id = habit.id AND effective_date <= $3
			ORDER BY effective_date DESC
			LIMIT 1
		) AS goal ON true
		WHERE habit.account_id = $1 AND habit.id = $2`, account, id, asOf).Scan(&goal)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return goal, err
}

func goalPosition(habitID, day string) (pgtype.UUID, pgtype.Date, error) {
	var id pgtype.UUID
	if err := id.Scan(habitID); err != nil || !id.Valid {
		return id, pgtype.Date{}, ErrNotFound
	}
	date, err := time.Parse(time.DateOnly, day)
	if err != nil || date.Year() < 1 || date.Format(time.DateOnly) != day {
		return id, pgtype.Date{}, ErrInvalidDay
	}
	return id, pgtype.Date{Time: date, Valid: true}, nil
}
