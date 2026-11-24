package nutrition

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const syncTestOwner = "sync-owner"

func openSyncTestStore(t *testing.T, ctx context.Context) *Store {
	t.Helper()
	store := NewStore(openNutritionTestPool(t, ctx))
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureAccount(ctx, syncTestOwner); err != nil {
		t.Fatal(err)
	}
	return store
}

func waitForBlockedQuery(t *testing.T, ctx context.Context, pool *pgxpool.Pool, application, query string) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT FROM pg_stat_activity
			WHERE application_name=$1 AND query LIKE '%' || $2 || '%' AND wait_event_type='Lock'
		)`, application, query).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("query %q did not wait for the test writer", query)
		case <-ticker.C:
		}
	}
}

func TestSyncSnapshotAndChangesDuringConcurrentWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	store := openSyncTestStore(t, ctx)
	tx, err := store.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	// Keep the read blocked after it samples the head, and a second writer
	// blocked before it can allocate a cursor for this account.
	if _, err := tx.Exec(ctx, `LOCK TABLE meals IN ACCESS EXCLUSIVE MODE;
		SELECT id FROM accounts WHERE id='sync-owner' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	first, err := readMeal(tx.QueryRow(ctx, `INSERT INTO meals (account_id, name, event_date, grams)
		VALUES ($1, 'First', '2026-11-24', 56) RETURNING `+mealColumns, syncTestOwner))
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := recordChange(ctx, tx, syncTestOwner, first.ID, syncUpsert, body); err != nil {
		t.Fatal(err)
	}

	config := store.db.Config()
	application := config.ConnConfig.RuntimeParams["search_path"] + "_concurrent"
	config.ConnConfig.RuntimeParams["application_name"] = application
	concurrentPool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	// Roll back the writer before waiting for the blocked clients on failure.
	defer func() {
		_ = tx.Rollback(context.Background())
		concurrentPool.Close()
	}()
	concurrent := NewStore(concurrentPool)
	type snapshotResult struct {
		snapshot SyncSnapshot
		err      error
	}
	snapshots := make(chan snapshotResult, 1)
	go func() {
		snapshot, err := concurrent.Snapshot(ctx, syncTestOwner)
		snapshots <- snapshotResult{snapshot: snapshot, err: err}
	}()
	waitForBlockedQuery(t, ctx, store.db, application, "FROM meals")

	writes := make(chan error, 1)
	go func() {
		_, err := concurrent.Create(ctx, syncTestOwner, "second", CreateMeal{Name: "Second", Date: "2026-11-24", Grams: 28})
		writes <- err
	}()
	waitForBlockedQuery(t, ctx, store.db, application, "FOR UPDATE")
	beforeCommit, err := store.Changes(ctx, syncTestOwner, 0, 1)
	if err != nil || beforeCommit.Cursor != 0 || len(beforeCommit.Changes) != 0 {
		t.Fatalf("visible event before the writer committed: %+v, %v", beforeCommit, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	result := <-snapshots
	if result.err != nil || result.snapshot.Cursor != 0 || len(result.snapshot.Meals) != 0 {
		t.Fatalf("snapshot paired an old head with new meals: %+v, %v", result.snapshot, result.err)
	}
	if err := <-writes; err != nil {
		t.Fatal(err)
	}

	firstPage, err := store.Changes(ctx, syncTestOwner, result.snapshot.Cursor, 1)
	if err != nil || firstPage.Cursor != 1 || !firstPage.HasMore || len(firstPage.Changes) != 1 ||
		firstPage.Changes[0].MealID != first.ID {
		t.Fatalf("first writer's change was lost: %+v, %v", firstPage, err)
	}
	secondPage, err := store.Changes(ctx, syncTestOwner, firstPage.Cursor, 1)
	if err != nil || secondPage.Cursor != 2 || secondPage.HasMore || len(secondPage.Changes) != 1 ||
		secondPage.Changes[0].Meal == nil || secondPage.Changes[0].Meal.Name != "Second" {
		t.Fatalf("second writer's change was lost: %+v, %v", secondPage, err)
	}
}

func TestSyncRetentionAndRecoveryFromSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	store := openSyncTestStore(t, ctx)
	input := CreateMeal{Name: "First", Date: "2026-11-24", Grams: 56}
	meal, err := store.Create(ctx, syncTestOwner, "first", input)
	if err != nil {
		t.Fatal(err)
	}
	const otherAccount = "other-owner"
	if err := store.EnsureAccount(ctx, otherAccount); err != nil {
		t.Fatal(err)
	}
	otherMeal, err := store.Create(ctx, otherAccount, "first", input)
	if err != nil {
		t.Fatal(err)
	}
	// Fill the retained window without running thousands of HTTP requests.
	err = pgx.BeginFunc(ctx, store.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO meal_changes (account_id, cursor, meal_id, kind, meal)
			SELECT original.account_id, history.cursor, original.meal_id, original.kind, original.meal
			FROM meal_changes original CROSS JOIN generate_series(2, $2) AS history(cursor)
			WHERE original.account_id=$1 AND original.cursor=1`, syncTestOwner, retainedSyncChanges); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE accounts SET sync_cursor=$2 WHERE id=$1`, syncTestOwner, retainedSyncChanges)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, syncTestOwner, "delete", meal.ID, meal.Revision); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []int64{0, retainedSyncChanges + 2} {
		if _, err := store.Changes(ctx, syncTestOwner, stale, 1); !errors.Is(err, ErrSnapshotRequired) {
			t.Fatalf("out-of-range cursor %d accepted: %v", stale, err)
		}
	}
	atFloor, err := store.Changes(ctx, syncTestOwner, 1, 1)
	if err != nil || atFloor.Cursor != 2 || !atFloor.HasMore || len(atFloor.Changes) != 1 {
		t.Fatalf("the cursor immediately before the retained window should be valid: %+v, %v", atFloor, err)
	}
	last, err := store.Changes(ctx, syncTestOwner, retainedSyncChanges, 1)
	if err != nil || last.Cursor != retainedSyncChanges+1 || last.HasMore || len(last.Changes) != 1 ||
		last.Changes[0].Kind != syncDelete || last.Changes[0].MealID != meal.ID || last.Changes[0].Meal != nil {
		t.Fatalf("unexpected deletion event: %+v, %v", last, err)
	}
	snapshot, err := store.Snapshot(ctx, syncTestOwner)
	if err != nil || snapshot.Cursor != last.Cursor || snapshot.Meals == nil || len(snapshot.Meals) != 0 {
		t.Fatalf("snapshot should restart sync at the new head: %+v, %v", snapshot, err)
	}
	var retained, revisions int
	err = store.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM meal_changes WHERE account_id=$1),
		(SELECT count(*) FROM meal_revisions WHERE account_id=$1)`, syncTestOwner).Scan(&retained, &revisions)
	if err != nil || retained != retainedSyncChanges || revisions != 1 {
		t.Fatalf("expected bounded sync history and the original revision: events=%d revisions=%d error=%v", retained, revisions, err)
	}
	otherPage, err := store.Changes(ctx, otherAccount, 0, 1)
	if err != nil || otherPage.Cursor != 1 || len(otherPage.Changes) != 1 || otherPage.Changes[0].MealID != otherMeal.ID {
		t.Fatalf("pruning touched another account: %+v, %v", otherPage, err)
	}
}
