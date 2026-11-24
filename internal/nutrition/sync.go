package nutrition

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

const (
	MaxSyncPageSize     = 200
	retainedSyncChanges = 10_000
	syncUpsert          = "upsert"
	syncDelete          = "delete"
)

var ErrSnapshotRequired = errors.New("sync cursor requires a new snapshot")

type SyncSnapshot struct {
	Cursor int64  `json:"cursor,string"`
	Meals  []Meal `json:"meals"`
}

type SyncPage struct {
	Cursor  int64        `json:"cursor,string"`
	HasMore bool         `json:"has_more"`
	Changes []SyncChange `json:"changes"`
}

type SyncChange struct {
	Cursor int64  `json:"cursor,string"`
	Kind   string `json:"kind"`
	MealID string `json:"meal_id"`
	Meal   *Meal  `json:"meal,omitempty"`
}

func recordChange(ctx context.Context, tx pgx.Tx, account, mealID, kind string, meal []byte) error {
	// The transaction already holds the account lock. Assigning the cursor
	// here prevents a lower cursor from becoming visible after a higher one.
	_, err := tx.Exec(ctx, `
		WITH head AS (
			UPDATE accounts SET sync_cursor=sync_cursor+1 WHERE id=$1
			RETURNING sync_cursor
		), pruned AS (
			DELETE FROM meal_changes USING head
			WHERE account_id=$1 AND cursor <= sync_cursor-$5
		)
		INSERT INTO meal_changes (account_id, cursor, meal_id, kind, meal)
		SELECT $1, sync_cursor, $2, $3, $4 FROM head`,
		account, mealID, kind, meal, retainedSyncChanges)
	return err
}

func (s *Store) Snapshot(ctx context.Context, account string) (SyncSnapshot, error) {
	var snapshot SyncSnapshot
	// The cursor and the current meals describe the same committed view.
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT sync_cursor FROM accounts WHERE id=$1`, account).Scan(&snapshot.Cursor); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+mealColumns+` FROM meals
			WHERE account_id=$1 AND deleted_at IS NULL ORDER BY id`, account)
		if err != nil {
			return err
		}
		snapshot.Meals, err = pgx.AppendRows([]Meal{}, rows, func(row pgx.CollectableRow) (Meal, error) {
			return readMeal(row)
		})
		return err
	})
	return snapshot, err
}

func (s *Store) Changes(ctx context.Context, account string, after int64, limit int) (SyncPage, error) {
	if limit < 1 || limit > MaxSyncPageSize {
		return SyncPage{}, errors.New("invalid sync page size")
	}
	page := SyncPage{Cursor: after}
	// Read the retention boundary and records together, even if a concurrent
	// write advances the cursor and prunes records during the request.
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var head int64
		if err := tx.QueryRow(ctx, `SELECT sync_cursor FROM accounts WHERE id=$1`, account).Scan(&head); err != nil {
			return err
		}
		if after < max(head-retainedSyncChanges, 0) || after > head {
			return ErrSnapshotRequired
		}
		rows, err := tx.Query(ctx, `SELECT cursor, kind, meal_id::text, meal FROM meal_changes
			WHERE account_id=$1 AND cursor>$2 ORDER BY cursor LIMIT $3`, account, after, limit+1)
		if err != nil {
			return err
		}
		page.Changes, err = pgx.AppendRows(make([]SyncChange, 0, limit+1), rows, func(row pgx.CollectableRow) (SyncChange, error) {
			var change SyncChange
			err := row.Scan(&change.Cursor, &change.Kind, &change.MealID, &change.Meal)
			return change, err
		})
		if err != nil {
			return err
		}
		if len(page.Changes) > limit {
			page.HasMore = true
			page.Changes = page.Changes[:limit]
		}
		if count := len(page.Changes); count > 0 {
			page.Cursor = page.Changes[count-1].Cursor
		}
		return nil
	})
	return page, err
}
