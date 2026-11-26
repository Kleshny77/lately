package nutrition

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"
)

const testUSDASource = "usda_food_data_central"

type testFallbackNutrientSource struct {
	testExternalNutrientSource
}

func (testFallbackNutrientSource) Name() string { return testUSDASource }

func requireNutrientPass(t *testing.T, store *Store, want bool, sources ...ExternalNutrientSource) {
	t.Helper()
	got, err := store.ProcessNextExternalNutrientSearch(t.Context(), sources...)
	if err != nil || got != want {
		t.Fatalf("nutrient pass processed=%t, want %t: %v", got, want, err)
	}
}

func advanceNutrientSourceDue(t *testing.T, f *inventoryFixture, jobID, source string) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), `WITH due AS (
		UPDATE product_nutrient_search_source_attempts SET next_attempt_at=statement_timestamp()-interval '1 second'
		WHERE search_id=$1 AND source=$2 RETURNING next_attempt_at
	)
	UPDATE product_nutrient_searches SET next_attempt_at=(SELECT next_attempt_at FROM due) WHERE id=$1`, jobID, source); err != nil {
		t.Fatal(err)
	}
}

func TestNutrientFallbackPersistsEvidenceAndPrefersOpenFoodFacts(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	composition := prepareProteinComposition(t, f, product, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(0)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	job, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil {
		t.Fatal(err)
	}

	var calls []string
	off := testExternalNutrientSource{supported: []string{"protein", "fiber", "iodine"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		calls = append(calls, openFoodFactsSource)
		return ExternalNutrientResult{}, &TemporaryNutrientSourceError{}
	}}
	usda := testFallbackNutrientSource{testExternalNutrientSource{supported: []string{"protein", "fiber", "iron"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		calls = append(calls, testUSDASource)
		result := testExternalFound(testExternalCandidate("fiber", 0), testExternalCandidate("iron", 200))
		result.SourceURL = "https://fdc.example.test/123"
		return result, nil
	}}}
	requireNutrientPass(t, f.store, true, off, usda)
	next := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if next.ID != job.ID || next.NextAttemptAt == nil || next.CompositionVersionID == nil || *next.CompositionVersionID != composition.ID ||
		!slices.Equal(next.MissingNutrientCodes, []string{"iodine"}) || len(next.ExternalResults) != 2 ||
		next.ExternalResult == nil || next.ExternalResult.Status != "unavailable" ||
		next.ExternalResults[0].Source != openFoodFactsSource || next.ExternalResults[1].Source != testUSDASource ||
		next.ExternalResults[1].SourceURL != "https://fdc.example.test/123" ||
		len(next.ExternalResults[1].Nutrients) != 2 || next.ExternalResults[1].Nutrients[0].AmountMilli != 0 ||
		!slices.Equal(calls, []string{openFoodFactsSource, testUSDASource}) {
		t.Fatalf("fallback lost evidence, source, zero, priority or deadline: %+v, calls=%v", next, calls)
	}

	restarted := NewStore(f.pool)
	requireNutrientPass(t, restarted, false, off, usda)
	advanceNutrientSourceDue(t, f, job.ID, openFoodFactsSource)
	requireNutrientPass(t, restarted, false, nil, usda)
	off.lookup = func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		calls = append(calls, openFoodFactsSource)
		return testExternalFound(testExternalCandidate("fiber", 4000), testExternalCandidate("iodine", 5),
			testExternalCandidate("protein", 5000)), nil
	}
	requireNutrientPass(t, restarted, true, off, usda)
	final := requireSearch(t, restarted, inventoryOwner, product.ID, "found")
	if final.ID != next.ID || final.NextAttemptAt != nil || len(final.MissingNutrientCodes) != 0 || len(final.ExternalResults) != 2 ||
		!slices.Equal(calls, []string{openFoodFactsSource, testUSDASource, openFoodFactsSource}) ||
		!reflect.DeepEqual(final.ExternalResult, &final.ExternalResults[0]) ||
		!slices.Equal(final.ExternalResults[0].Nutrients, []ExternalNutrientCandidate{
			testExternalCandidate("fiber", 4000), testExternalCandidate("iodine", 5),
		}) || !slices.Equal(final.ExternalResults[1].Nutrients, []ExternalNutrientCandidate{testExternalCandidate("iron", 200)}) {
		t.Fatalf("shared retry changed terminal fallback or ignored higher-precedence evidence: %+v, calls=%v", final, calls)
	}
	var persisted ExternalNutrientResult
	if err := f.pool.QueryRow(ctx, `SELECT result FROM product_nutrient_search_source_attempts WHERE search_id=$1 AND source=$2`,
		job.ID, testUSDASource).Scan(&persisted); err != nil || !slices.Equal(persisted.Nutrients, next.ExternalResults[1].Nutrients) {
		t.Fatalf("projection discarded internally valid fallback candidates: %+v: %v", persisted, err)
	}
}

func TestNutrientFallbackKeepsSeparateCooldowns(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	job, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil {
		t.Fatal(err)
	}

	offCalls, usdaCalls := 0, 0
	off := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		offCalls++
		if offCalls == 1 {
			return ExternalNutrientResult{}, &TemporaryNutrientSourceError{}
		}
		return testExternalFound(testExternalCandidate("fiber", 2)), nil
	}}
	usda := testFallbackNutrientSource{testExternalNutrientSource{supported: []string{"iodine"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		usdaCalls++
		if usdaCalls == 1 {
			return ExternalNutrientResult{}, &TemporaryNutrientSourceError{RetryAfter: 10 * time.Minute}
		}
		return testExternalFound(testExternalCandidate("iodine", 3)), nil
	}}}
	requireNutrientPass(t, f.store, true, off, usda)
	failed := requireSearch(t, f.store, inventoryOwner, product.ID, "no_local_evidence")
	if failed.NextAttemptAt == nil || !hasNutrientRetryDelay(failed, time.Minute) || offCalls != 1 || usdaCalls != 1 {
		t.Fatalf("independent failures did not preserve earliest due time: %+v", failed)
	}
	advanceNutrientSourceDue(t, f, job.ID, openFoodFactsSource)
	requireNutrientPass(t, f.store, true, off, usda)
	partial := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if partial.NextAttemptAt == nil || partial.NextAttemptAt.Sub(failed.UpdatedAt) < 10*time.Minute-time.Second ||
		!slices.Equal(partial.MissingNutrientCodes, []string{"iodine"}) || offCalls != 2 || usdaCalls != 1 {
		t.Fatalf("higher source broke the other catalog's cooldown: %+v, calls=%d/%d", partial, offCalls, usdaCalls)
	}
	if boosted, err := f.store.PrioritizeNutrientSearchWithSource(ctx, inventoryOwner, product.ID, off, usda); err != nil ||
		!reflect.DeepEqual(boosted, partial) {
		t.Fatalf("manual priority changed the remaining cooldown: %+v: %v", boosted, err)
	}
	advanceNutrientSourceDue(t, f, job.ID, testUSDASource)
	requireNutrientPass(t, f.store, false, off)
	requireSearchProcessed(t, f.store, false)
	requireNutrientPass(t, f.store, true, off, usda)
	final := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if final.NextAttemptAt != nil || offCalls != 2 || usdaCalls != 2 || len(final.MissingNutrientCodes) != 0 {
		t.Fatalf("remaining provider did not resume independently: %+v, calls=%d/%d", final, offCalls, usdaCalls)
	}
}

func TestNutrientFallbackStopsRetryWhenGapIsFilled(t *testing.T) {
	f := openInventoryFixture(t)
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	queued, err := f.store.PrioritizeNutrientSearch(t.Context(), inventoryOwner, product.ID)
	if err != nil {
		t.Fatal(err)
	}
	off := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return ExternalNutrientResult{}, &TemporaryNutrientSourceError{}
	}}
	usda := testFallbackNutrientSource{testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return testExternalFound(testExternalCandidate("fiber", 0)), nil
	}}}
	requireNutrientPass(t, f.store, true, off, usda)
	final := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	var pending bool
	err = f.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM product_nutrient_search_source_attempts
		WHERE search_id=$1 AND next_attempt_at IS NOT NULL)`, queued.ID).Scan(&pending)
	if err != nil || pending || final.NextAttemptAt != nil || len(final.MissingNutrientCodes) != 0 ||
		len(final.ExternalResults) != 2 || final.ExternalResults[1].Status != "found" {
		t.Fatalf("completed fallback kept an unnecessary repetition: %+v, pending=%t: %v", final, pending, err)
	}
}

func TestNutrientFallbackChecksNewCatalogOnlyByRequestForOldTerminal(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	queued, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil {
		t.Fatal(err)
	}
	off := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return testExternalFound(testExternalCandidate("fiber", 0)), nil
	}}
	requireNutrientPass(t, f.store, true, off)
	first := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if first.ExternalResult == nil || len(first.ExternalResults) != 0 {
		t.Fatalf("single OFF adapter lost compatibility: %+v", first)
	}
	off.lookup = func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		t.Fatal("previously found catalog should not re-query on enabling another")
		return ExternalNutrientResult{}, nil
	}
	usda := testFallbackNutrientSource{testExternalNutrientSource{supported: []string{"fiber", "iodine"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return testExternalFound(testExternalCandidate("iodine", 3)), nil
	}}}
	requireNutrientPass(t, f.store, false, off, usda)
	requested, err := f.store.PrioritizeNutrientSearchWithSource(ctx, inventoryOwner, product.ID, off, usda)
	if err != nil || requested.ID != queued.ID || !requested.Priority {
		t.Fatalf("explicit request failed to start a newly configured catalog: %+v: %v", requested, err)
	}
	requireNutrientPass(t, f.store, true, off, usda)
	final := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if len(final.ExternalResults) != 2 || !reflect.DeepEqual(final.ExternalResult, first.ExternalResult) ||
		final.ExternalResults[1].Source != testUSDASource || len(final.MissingNutrientCodes) != 0 {
		t.Fatalf("expanding coverage discarded earlier outcome: %+v", final)
	}
}

func TestNutrientFallbackRestartPublishesSavedTerminalRetry(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	job, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil {
		t.Fatal(err)
	}
	off := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return ExternalNutrientResult{}, &TemporaryNutrientSourceError{}
	}}
	requireNutrientPass(t, f.store, true, off)
	advanceNutrientSourceDue(t, f, job.ID, openFoodFactsSource)
	claim := externalNutrientClaim{job: nutrientSearchJob{id: job.ID}}
	if err := f.pool.QueryRow(ctx, `UPDATE product_nutrient_searches
		SET claim_token=gen_random_uuid(), claim_until=statement_timestamp()+interval '1 minute'
		WHERE id=$1 RETURNING claim_token::text`, job.ID).Scan(&claim.token); err != nil {
		t.Fatal(err)
	}
	checkpoint := ExternalNutrientResult{Source: openFoodFactsSource, Status: "found",
		SourceURL: "https://world.openfoodfacts.example.test/product", Nutrients: []ExternalNutrientCandidate{testExternalCandidate("fiber", 5)}}
	if _, saved, err := f.store.recordNutrientSourceAttempt(ctx, claim, checkpoint, 0, true); err != nil || !saved {
		t.Fatalf("save successful response before simulated crash: %t: %v", saved, err)
	}
	restarted := NewStore(f.pool)
	requireNutrientPass(t, restarted, false, off)
	if _, err := f.pool.Exec(ctx, `UPDATE product_nutrient_searches
		SET claim_until=statement_timestamp()-interval '1 second' WHERE id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	off.lookup = func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		t.Fatal("recovery re-fetched a checkpointed terminal attempt")
		return ExternalNutrientResult{}, nil
	}
	requireNutrientPass(t, restarted, true, off)
	final := requireSearch(t, restarted, inventoryOwner, product.ID, "found")
	if final.NextAttemptAt != nil || !reflect.DeepEqual(final.ExternalResult, &checkpoint) {
		t.Fatalf("recovery did not publish the completed checkpoint: %+v", final)
	}
	requireNutrientPass(t, restarted, false, off)
}

func TestNutrientFallbackPreservesFirstProviderWhenSecondIsCancelled(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	job, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil {
		t.Fatal(err)
	}
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	off := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return testExternalFound(testExternalCandidate("fiber", 0)), nil
	}}
	usda := testFallbackNutrientSource{testExternalNutrientSource{supported: []string{"iodine"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		cancel()
		return ExternalNutrientResult{}, workerCtx.Err()
	}}}
	if processed, err := f.store.ProcessNextExternalNutrientSearch(workerCtx, off, usda); processed || !errors.Is(err, context.Canceled) {
		t.Fatalf("worker cancellation processed=%t: %v", processed, err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE product_nutrient_searches
		SET claim_until=statement_timestamp()-interval '1 second' WHERE id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	off.lookup = func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		t.Fatal("restart lost first provider evidence")
		return ExternalNutrientResult{}, nil
	}
	usda.lookup = func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return testExternalFound(testExternalCandidate("iodine", 3)), nil
	}
	requireNutrientPass(t, NewStore(f.pool), true, off, usda)
	found := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if len(found.ExternalResults) != 2 || len(found.MissingNutrientCodes) != 0 || found.NextAttemptAt != nil {
		t.Fatalf("restart did not combine checkpoints: %+v", found)
	}
}
