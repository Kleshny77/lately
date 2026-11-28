package habits

import (
	"context"
	"errors"
	"strings"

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
	var commandID pgtype.UUID
	if err := commandID.Scan(completionID); err != nil || !commandID.Valid ||
		!strings.EqualFold(commandID.String(), completionID) {
		return false, ErrInvalidCompletionID
	}

	var created bool
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		result, err := tx.Exec(ctx, `
			INSERT INTO habit_completions (account_id, habit_id, completion_id, completed_on)
			SELECT account_id, id, $3::uuid, $4::date
			FROM habits
			WHERE account_id = $1 AND id = $2 AND compound_from IS NULL
			ON CONFLICT (account_id, habit_id, completion_id) DO NOTHING`, account, id, commandID, completedOn)
		if err != nil {
			return err
		}
		if result.RowsAffected() != 0 {
			created = true
			return nil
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
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if compound {
			return ErrCompoundHabit
		}
		if sameDay == nil {
			return ErrNotFound
		}
		if !*sameDay {
			return ErrCompletionConflict
		}
		return nil
	})
	return created && err == nil, err
}
