package habits

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	ErrInvalidCompletionID = errors.New("habit completion ID must be a UUID")
	ErrCompletionConflict  = errors.New("habit completion ID was already used for another day")
)

// RecordCompletion records one repetition. A retry on the original day returns false.
func (s *Store) RecordCompletion(ctx context.Context, account, habitID, day, completionID string) (bool, error) {
	id, completedOn, err := habitDay(habitID, day)
	if err != nil {
		return false, err
	}
	commandID, err := parseCompletionID(completionID)
	if err != nil {
		return false, err
	}

	var created bool
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var err error
		created, err = recordCompletion(ctx, tx, account, id, completedOn, commandID)
		return err
	})
	return created && err == nil, err
}

func parseCompletionID(completionID string) (pgtype.UUID, error) {
	id, valid := parseClientHabitID(completionID)
	if !valid {
		return id, ErrInvalidCompletionID
	}
	return id, nil
}

func recordCompletion(ctx context.Context, tx pgx.Tx, account string, id pgtype.UUID, completedOn pgtype.Date, commandID pgtype.UUID) (bool, error) {
	result, err := tx.Exec(ctx, `
		INSERT INTO habit_completions (account_id, habit_id, completion_id, completed_on)
		SELECT account_id, id, $3::uuid, $4::date
		FROM habits
		WHERE account_id = $1 AND id = $2 AND compound_from IS NULL
		ON CONFLICT (account_id, habit_id, completion_id) DO NOTHING`, account, id, commandID, completedOn)
	if err != nil {
		return false, err
	}
	if result.RowsAffected() != 0 {
		return true, nil
	}

	// A separate statement sees the row that won a concurrent insert.
	var compound bool
	var sameDay *bool
	err = tx.QueryRow(ctx, `
		SELECT habit.compound_from IS NOT NULL, (
			SELECT completed_on = $4 FROM habit_completions
			WHERE account_id = habit.account_id AND habit_id = habit.id AND completion_id = $3
		)
		FROM habits AS habit
		WHERE habit.account_id = $1 AND habit.id = $2`,
		account, id, commandID, completedOn).Scan(&compound, &sameDay)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	if compound {
		return false, ErrCompoundHabit
	}
	if sameDay == nil {
		return false, ErrNotFound
	}
	if !*sameDay {
		return false, ErrCompletionConflict
	}
	return false, nil
}
