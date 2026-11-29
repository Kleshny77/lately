package diary

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var ErrClarificationIDReused = errors.New("diary clarification ID was already used for different content")

// RecordClarification appends one confirmed event or accepts an exact replay.
func (s *Store) RecordClarification(ctx context.Context, account, date, entryID, clarificationID, event string) (bool, error) {
	entry, day, err := parseEntryKey(entryID, date)
	if err != nil {
		return false, err
	}
	clarification, err := parseEntryID(clarificationID)
	if err != nil {
		return false, err
	}
	if !validPostgresText(event) || strings.TrimSpace(event) == "" {
		return false, ErrInvalidText
	}

	created := false
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// Verify the exact target before inspecting the key, and serialize positions for this entry.
		var exists int
		err := tx.QueryRow(ctx, `
			SELECT 1 FROM diary_entries
			WHERE account_id = $1 AND id = $2 AND entry_date = $3 FOR UPDATE`, account, entry, day).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		inserted, err := tx.Exec(ctx, `
			INSERT INTO diary_entry_clarifications (account_id, clarification_id, entry_id, event)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (account_id, clarification_id) DO NOTHING`, account, clarification, entry, event)
		if err != nil {
			return err
		}
		if inserted.RowsAffected() == 1 {
			created = true
			return refreshDayTitleAfterEvents(ctx, tx, account, day)
		}

		// A conflicting request for another entry may have just committed the same key.
		var savedEntry pgtype.UUID
		var savedEvent string
		if err := tx.QueryRow(ctx, `
			SELECT entry_id, event FROM diary_entry_clarifications
			WHERE account_id = $1 AND clarification_id = $2`, account, clarification).Scan(&savedEntry, &savedEvent); err != nil {
			return err
		}
		if savedEntry != entry || savedEvent != event {
			return ErrClarificationIDReused
		}
		return nil
	})
	return created && err == nil, err
}
