package nutrition

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestNutrientSourceDeferralsPreserveRetryBudgetAndFallback(t *testing.T) {
	for _, previousRetries := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("previous_retries_%d", previousRetries), func(t *testing.T) {
			f := openInventoryFixture(t)
			identity := testPackageIdentity()
			product := createReadingTestProduct(t, f, inventoryOwner, &identity)
			job, err := f.store.PrioritizeNutrientSearch(t.Context(), inventoryOwner, product.ID)
			if err != nil {
				t.Fatal(err)
			}
			offCalls, usdaCalls := 0, 0
			off := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
				offCalls++
				return testExternalFound(testExternalCandidate("fiber", 0)), nil
			}}
			failure := &TemporaryNutrientSourceError{RetryAfter: time.Minute}
			usda := testFallbackNutrientSource{testExternalNutrientSource{supported: []string{"iodine"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
				usdaCalls++
				return ExternalNutrientResult{}, failure
			}}}
			assertCount := func(want int) {
				t.Helper()
				var count int
				if err := f.pool.QueryRow(t.Context(), `SELECT automatic_retry_count FROM product_nutrient_search_source_attempts
					WHERE search_id=$1 AND source=$2`, job.ID, testUSDASource).Scan(&count); err != nil || count != want {
					t.Fatalf("retry count=%d, want %d: %v", count, want, err)
				}
			}
			for range previousRetries {
				requireNutrientPass(t, f.store, true, off, usda)
				advanceNutrientSourceDue(t, f, job.ID, testUSDASource)
			}
			// Only this fixture's row is made due, so the worker never waits for a clock.
			for extension := range 3 {
				wait := time.Duration(23+extension) * time.Second
				failure = &TemporaryNutrientSourceError{RetryAfter: wait, Deferred: true}
				restarted := NewStore(f.pool)
				requireNutrientPass(t, restarted, true, off, usda)
				deferred := requireSearch(t, restarted, inventoryOwner, product.ID, "found")
				assertCount(previousRetries)
				if !hasNutrientRetryDelay(deferred, wait) || len(deferred.ExternalResults) != 2 ||
					deferred.ExternalResults[0].Status != "found" || deferred.ExternalResults[1].Status != "unavailable" || offCalls != 1 {
					t.Fatalf("deferral lost its deadline or successful alternate source: %+v, OFF calls=%d", deferred, offCalls)
				}
				requireNutrientPass(t, restarted, false, off, usda)
				advanceNutrientSourceDue(t, f, job.ID, testUSDASource)
			}
			// A real failure still reserves the next retry, or stops at the old limit.
			failure = &TemporaryNutrientSourceError{RetryAfter: time.Minute}
			requireNutrientPass(t, f.store, true, off, usda)
			after := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
			assertCount(min(2, previousRetries+1))
			wantDelay := automaticRetryDelay(failure, previousRetries)
			if (wantDelay == 0 && after.NextAttemptAt != nil) || (wantDelay > 0 && !hasNutrientRetryDelay(after, wantDelay)) ||
				usdaCalls != previousRetries+4 || offCalls != 1 {
				t.Fatalf("actual failure changed retry limit: %+v, calls USDA=%d/OFF=%d", after, usdaCalls, offCalls)
			}
		})
	}
}

func TestNutrientSourceDeferralMigrationPreservesScheduledAttempt(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	if _, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID); err != nil {
		t.Fatal(err)
	}
	source := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return ExternalNutrientResult{}, &TemporaryNutrientSourceError{RetryAfter: time.Hour}
	}}
	requireNutrientPass(t, f.store, true, source)
	before := requireSearch(t, f.store, inventoryOwner, product.ID, "no_local_evidence")
	// Recreate exactly the previous CHECK and version, keeping real scheduled data.
	if _, err := f.pool.Exec(ctx, `ALTER TABLE product_nutrient_search_source_attempts
		DROP CONSTRAINT nutrient_source_retry_is_unavailable,
		ADD CONSTRAINT product_nutrient_search_source_attempts_check1 CHECK (
			next_attempt_at IS NULL OR (automatic_retry_count > 0 AND COALESCE(result->>'status' = 'unavailable', false)));
		DELETE FROM schema_migrations WHERE version=25`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE product_nutrient_search_source_attempts SET automatic_retry_count=0 WHERE search_id=$1`, before.ID); err == nil {
		t.Fatal("old schema unexpectedly accepted a first deferred lookup")
	}
	for range 2 {
		if err := f.store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	after := requireSearch(t, f.store, inventoryOwner, product.ID, "no_local_evidence")
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("migration changed saved response or deadline: before=%+v after=%+v", before, after)
	}
	requireRetryCount(t, f, before.ID, 1)
	if _, err := f.pool.Exec(ctx, `UPDATE product_nutrient_search_source_attempts SET automatic_retry_count=0 WHERE search_id=$1`, before.ID); err != nil {
		t.Fatalf("new schema rejected a first deferred lookup: %v", err)
	}
	// The separate provider/result identity invariant must survive this migration.
	if _, err := f.pool.Exec(ctx, `UPDATE product_nutrient_search_source_attempts SET result=jsonb_set(result,'{source}','"another_source"') WHERE search_id=$1`, before.ID); err == nil {
		t.Fatal("migration removed the provider/result identity invariant")
	}
	_, err := f.pool.Exec(ctx, `UPDATE product_nutrient_search_source_attempts SET result=jsonb_set(result,'{status}','"found"') WHERE search_id=$1`, before.ID)
	var constraint *pgconn.PgError
	if !errors.As(err, &constraint) || constraint.Code != "23514" || constraint.ConstraintName != "nutrient_source_retry_is_unavailable" {
		t.Fatalf("scheduled terminal result bypassed the retained CHECK: %v", err)
	}
}
