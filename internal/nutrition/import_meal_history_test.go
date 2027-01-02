package nutrition

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestImportMealHistoryPreservesSourceAndRetriesAfterRollback(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	store := NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const account = "synthetic-history-owner"
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	plan := syntheticMealHistoryPlan(t)

	assertEmpty := func(store *Store) {
		t.Helper()
		if got := mealHistoryCounts(t, store.db); got != [4]int{} {
			t.Fatalf("unfinished import wrote meals, revisions, operations or sync changes: %v", got)
		}
		snapshot, err := store.Snapshot(ctx, account)
		if err != nil || snapshot.Cursor != 0 || len(snapshot.Meals) != 0 {
			t.Fatalf("unfinished import changed the snapshot: %+v, %v", snapshot, err)
		}
	}
	incomplete := plan
	incomplete.Revisions = plan.Revisions[:2]
	if _, err := store.ImportMealHistory(ctx, account, incomplete); err == nil {
		t.Fatal("incomplete history was accepted")
	}
	assertEmpty(store)

	// Force the transaction to fail at the third insert, after verifying the
	// first two revisions already exist inside that same transaction.
	if _, err := pool.Exec(ctx, `
		CREATE FUNCTION stop_history_import() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.revision = 3 THEN
				IF (SELECT count(*) FROM meal_revisions
				    WHERE account_id = NEW.account_id AND meal_id = NEW.meal_id) <> 2 THEN
					RAISE EXCEPTION 'missing test prefix before interruption';
				END IF;
				RAISE EXCEPTION 'synthetic stop after revision two';
			END IF;
			RETURN NEW;
		END;
		$$;
		CREATE TRIGGER stop_history_import BEFORE INSERT ON meal_revisions
		FOR EACH ROW EXECUTE FUNCTION stop_history_import()
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ImportMealHistory(ctx, account, plan); err == nil || !strings.Contains(err.Error(), "synthetic stop after revision two") {
		t.Fatalf("expected interruption after the first edit, got %v", err)
	}
	assertEmpty(store)
	if _, err := pool.Exec(ctx, `DROP TRIGGER stop_history_import ON meal_revisions`); err != nil {
		t.Fatal(err)
	}

	reopen := func(pool *pgxpool.Pool) *Store {
		t.Helper()
		result, err := pgxpool.NewWithConfig(ctx, pool.Config())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(result.Close)
		pool.Close()
		return NewStore(result)
	}
	store = reopen(pool)
	assertEmpty(store)

	first, err := store.ImportMealHistory(ctx, account, plan)
	if err != nil {
		t.Fatal(err)
	}
	store = reopen(store.db)
	assertImportedMealHistory(t, store, account, first, plan)
	replayed, err := store.ImportMealHistory(ctx, account, plan)
	if err != nil || !reflect.DeepEqual(replayed, first) {
		t.Fatalf("replay changed the imported receipt: %+v, %v", replayed, err)
	}
	if first.ID == "" || first.Revision != 3 || first.Date != "2000-01-02" || first.Grams != 100 ||
		first.ProteinMg == nil || *first.ProteinMg != 12000 || first.ConsumedAt != nil ||
		!first.RecordedAt.Equal(plan.Revisions[0].ChangedAt) {
		t.Fatalf("unexpected final meal receipt: %+v", first)
	}
	conflicting := plan
	conflicting.Revisions = append([]MealHistoryRevision(nil), plan.Revisions...)
	conflicting.Revisions[1].Reason = "Другая причина для того же исходного ID"
	if _, err := store.ImportMealHistory(ctx, account, conflicting); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("changed history did not conflict with the original operation: %v", err)
	}
	if got := mealHistoryCounts(t, store.db); got != [4]int{1, 3, 1, 1} {
		t.Fatalf("expected one meal, three revisions, one receipt and one event after replay: %v", got)
	}
	assertImportedMealHistory(t, store, account, first, plan)
}

func TestImportMealHistoryRejectsAnExistingFlatImport(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPool(t, ctx)
	store := NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const account = "synthetic-previous-import"
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	plan := syntheticMealHistoryPlan(t)
	initial := plan.Revisions[0]
	previousImportKey := fmt.Sprintf("prime-meal-%x", sha256.Sum256([]byte(plan.SourceRecordID)))
	previous, err := store.Create(ctx, account, previousImportKey, CreateMeal{
		Name: initial.Name, Date: initial.Date, Grams: initial.Grams, ProteinMgPer100g: initial.ProteinMgPer100g,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ImportMealHistory(ctx, account, plan); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("an existing import should require reconciliation, got: %v", err)
	}
	current, err := store.Meal(ctx, account, previous.ID)
	if err != nil || !reflect.DeepEqual(current, previous) {
		t.Fatalf("existing import was changed: %+v, %v", current, err)
	}
	if got := mealHistoryCounts(t, pool); got != [4]int{1, 1, 1, 1} {
		t.Fatalf("conflict changed the target rows: %v", got)
	}
	snapshot, err := store.Snapshot(ctx, account)
	if err != nil || snapshot.Cursor != 1 || !reflect.DeepEqual(snapshot.Meals, []Meal{previous}) {
		t.Fatalf("conflict changed the previous import snapshot: %+v, %v", snapshot, err)
	}
}

func syntheticMealHistoryPlan(t *testing.T) MealHistoryImport {
	t.Helper()
	source, err := exec.CommandContext(t.Context(), "python3", "-B", "../../scripts/plan_meal_history_import.py", "--synthetic-plan").Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("synthetic history planner failed: %s", exit.Stderr)
		}
		t.Fatal(err)
	}
	var plan MealHistoryImport
	if err := json.Unmarshal(source, &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Revisions) != 3 {
		t.Fatalf("expected a creation, an edit and a hide in the fixture, got %d versions", len(plan.Revisions))
	}
	return plan
}

func mealHistoryCounts(t *testing.T, pool *pgxpool.Pool) [4]int {
	t.Helper()
	var got [4]int
	if err := pool.QueryRow(t.Context(), `
		SELECT (SELECT count(*) FROM meals), (SELECT count(*) FROM meal_revisions),
		       (SELECT count(*) FROM meal_operations), (SELECT count(*) FROM meal_changes)
	`).Scan(&got[0], &got[1], &got[2], &got[3]); err != nil {
		t.Fatal(err)
	}
	return got
}

func assertImportedMealHistory(t *testing.T, store *Store, account string, meal Meal, plan MealHistoryImport) {
	t.Helper()
	ctx := t.Context()
	var deletedAt time.Time
	if err := store.db.QueryRow(ctx, `SELECT deleted_at FROM meals WHERE account_id=$1 AND id=$2`,
		account, meal.ID).Scan(&deletedAt); err != nil || !deletedAt.Equal(plan.Revisions[2].ChangedAt) {
		t.Fatalf("deletion time did not match the source: %v, %v", deletedAt, err)
	}

	rows, err := store.db.Query(ctx, `
		SELECT revision, recorded_at, snapshot FROM meal_revisions
		WHERE account_id=$1 AND meal_id=$2 ORDER BY revision
	`, account, meal.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	wantProtein := [...]int{18000, 12000, 12000}
	for index, source := range plan.Revisions {
		if !rows.Next() {
			t.Fatalf("missing archived revision %d: %v", index+1, rows.Err())
		}
		var revision int64
		var at time.Time
		var data []byte
		if err := rows.Scan(&revision, &at, &data); err != nil {
			t.Fatal(err)
		}
		var archived struct {
			Meal
			Source struct {
				RecordID   string   `json:"source_record_id"`
				RevisionID string   `json:"source_revision_id"`
				Reason     string   `json:"reason"`
				Unix       string   `json:"source_unix"`
				Raw        []string `json:"source_raw"`
				Active     bool     `json:"active"`
			} `json:"history_import"`
		}
		if err := json.Unmarshal(data, &archived); err != nil {
			t.Fatal(err)
		}
		if revision != int64(index+1) || archived.Revision != revision || !at.Equal(source.ChangedAt) ||
			archived.ID != meal.ID || archived.Name != source.Name || archived.Date != source.Date || archived.Grams != source.Grams ||
			archived.ProteinMg == nil || *archived.ProteinMg != wantProtein[index] ||
			!archived.RecordedAt.Equal(plan.Revisions[0].ChangedAt) || archived.ConsumedAt != nil {
			t.Fatalf("revision %d changed identity, order, date, clocks or amount: %+v at %s", revision, archived, at)
		}
		origin := archived.Source
		if origin.RecordID != plan.SourceRecordID || origin.RevisionID != source.SourceRevisionID ||
			origin.Reason != source.Reason || origin.Unix != source.SourceUnix || origin.Active != source.Active ||
			!reflect.DeepEqual(origin.Raw, source.SourceRaw) {
			t.Fatalf("revision %d did not preserve source evidence: %+v", revision, origin)
		}
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("unexpected additional archived history: %v", rows.Err())
	}
	snapshot, err := store.Snapshot(ctx, account)
	if err != nil || snapshot.Cursor != 1 || len(snapshot.Meals) != 0 {
		t.Fatalf("hidden import is visible in the account snapshot: %+v, %v", snapshot, err)
	}
	changes, err := store.Changes(ctx, account, 0, 10)
	if err != nil || changes.Cursor != 1 || changes.HasMore || len(changes.Changes) != 1 ||
		changes.Changes[0].Kind != syncDelete || changes.Changes[0].MealID != meal.ID || changes.Changes[0].Meal != nil {
		t.Fatalf("expected a single tombstone, got %+v, %v", changes, err)
	}
	summary, err := store.Summary(ctx, account, meal.Date)
	if err != nil || summary.MealCount != 0 {
		t.Fatalf("hidden import changed the day's total: %+v, %v", summary, err)
	}
	if _, err := store.Meal(ctx, account, meal.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ordinary reads should still hide a removed meal: %v", err)
	}
	_, err = store.History(ctx, account, meal.ID)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("ordinary history should still hide a removed meal: %v", err)
	}
}
