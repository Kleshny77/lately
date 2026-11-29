package habits

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var ErrHabitNameAmbiguous = errors.New("more than one habit matches the name")

func NormalizeHabitNameForLookup(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// RecordNamedCompletion keeps the lookup and the write in the caller's transaction.
func RecordNamedCompletion(ctx context.Context, tx pgx.Tx, account, name, day, completionID string) (Habit, error) {
	name, err := habitName(name)
	if err != nil {
		return Habit{}, err
	}
	completedOn, err := calendarDay(day)
	if err != nil {
		return Habit{}, err
	}
	commandID, err := parseCompletionID(completionID)
	if err != nil {
		return Habit{}, err
	}

	id, savedName, err := findHabitByName(ctx, tx, account, NormalizeHabitNameForLookup(name))
	if err != nil {
		return Habit{}, err
	}
	if _, err := recordCompletion(ctx, tx, account, id, completedOn, commandID); err != nil {
		return Habit{}, err
	}
	return Habit{ID: id.String(), Name: savedName}, nil
}

func findHabitByName(ctx context.Context, tx pgx.Tx, account, normalizedName string) (pgtype.UUID, string, error) {
	// Normalize in Go so matching does not depend on the database collation.
	rows, err := tx.Query(ctx, `SELECT id, name FROM habits WHERE account_id = $1`, account)
	if err != nil {
		return pgtype.UUID{}, "", err
	}
	defer rows.Close()

	var matchedID pgtype.UUID
	var matchedName string
	for rows.Next() {
		var id pgtype.UUID
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return pgtype.UUID{}, "", err
		}
		if NormalizeHabitNameForLookup(name) != normalizedName {
			continue
		}
		if matchedID.Valid {
			return pgtype.UUID{}, "", ErrHabitNameAmbiguous
		}
		matchedID, matchedName = id, name
	}
	if err := rows.Err(); err != nil {
		return pgtype.UUID{}, "", err
	}
	if !matchedID.Valid {
		return pgtype.UUID{}, "", ErrNotFound
	}
	return matchedID, matchedName, nil
}
