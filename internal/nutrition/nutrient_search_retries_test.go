package nutrition

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"lately/internal/packagelabel"
)

func requireRetryCount(t *testing.T, fixture *inventoryFixture, jobID string, want int) {
	t.Helper()
	var count int
	err := fixture.pool.QueryRow(t.Context(), `SELECT COALESCE((
		SELECT automatic_retry_count FROM product_nutrient_search_source_attempts WHERE search_id=$1 AND source=$2
	),0)`, jobID, openFoodFactsSource).Scan(&count)
	if err != nil || count != want {
		t.Fatalf("retry count=%d, want %d: %v", count, want, err)
	}
}

func makeNutrientRetryDue(t *testing.T, fixture *inventoryFixture, jobID string) {
	t.Helper()
	if _, err := fixture.pool.Exec(t.Context(), `WITH due AS (
		UPDATE product_nutrient_search_source_attempts SET next_attempt_at=statement_timestamp()-interval '1 second'
		WHERE search_id=$1 AND source=$2 RETURNING next_attempt_at
	)
	UPDATE product_nutrient_searches SET next_attempt_at=(SELECT next_attempt_at FROM due) WHERE id=$1`, jobID, openFoodFactsSource); err != nil {
		t.Fatal(err)
	}
}

func hasNutrientRetryDelay(search NutrientSearch, want time.Duration) bool {
	if search.NextAttemptAt == nil {
		return false
	}
	// A source checkpoint starts the pause, then the worker publishes the result.
	delay := search.NextAttemptAt.Sub(search.UpdatedAt)
	return delay <= want && delay >= want-time.Second
}

func TestExternalNutrientSearchPersistsAndLimitsAutomaticRetries(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	receipt, _, err := f.store.CreateReceipt(ctx, inventoryOwner, searchTestReceipt("127", time.Now().Add(-time.Hour), product.Identity))
	if err != nil || len(receipt.Items) != 1 || receipt.Items[0].ProductID == nil || *receipt.Items[0].ProductID != product.ID {
		t.Fatalf("save receipt with identified product: %+v: %v", receipt, err)
	}
	version := prepareProteinComposition(t, f, product, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(0)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	queued := requireSearch(t, f.store, inventoryOwner, product.ID, "queued")
	if queued.Priority {
		t.Fatal("automatically queued job already has manual priority")
	}
	failure := errors.New("test catalog failure")
	temporary := TemporaryNutrientSourceError{Err: failure}
	if !errors.Is(&temporary, failure) || temporary.Error() != failure.Error() {
		t.Fatal("temporary error does not expose its cause")
	}
	calls := 0
	source := testExternalNutrientSource{supported: []string{"iodine", "protein", "fiber", "iodine"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		calls++
		return ExternalNutrientResult{}, &temporary
	}}

	restarted := NewStore(f.pool)
	requireExternalSearchProcessed(t, f.store, source, true)
	first := requireSearch(t, restarted, inventoryOwner, product.ID, "found")
	if first.ID != queued.ID || first.Priority || !hasNutrientRetryDelay(first, time.Minute) ||
		first.CompositionVersionID == nil || *first.CompositionVersionID != version.ID ||
		first.ExternalResult == nil || first.ExternalResult.Status != "unavailable" ||
		!slices.Equal(first.MissingNutrientCodes, []string{"fiber", "iodine"}) {
		t.Fatalf("first attempt lost known values or retry schedule: %+v", first)
	}
	requireRetryCount(t, f, queued.ID, 1)
	boosted, err := restarted.PrioritizeNutrientSearchWithSource(ctx, inventoryOwner, product.ID, source)
	if err != nil || !boosted.Priority || boosted.UpdatedAt.Before(first.UpdatedAt) {
		t.Fatalf("manual priority = %+v: %v", boosted, err)
	}
	first.Priority, first.UpdatedAt = true, boosted.UpdatedAt
	if !reflect.DeepEqual(boosted, first) {
		t.Fatalf("manual boost changed planned retry or previous evidence: %+v, want %+v", boosted, first)
	}
	requireRetryCount(t, f, queued.ID, 1)
	requireExternalSearchProcessed(t, restarted, source, false)

	makeNutrientRetryDue(t, f, queued.ID)
	requireSearchProcessed(t, restarted, false)
	temporary.RetryAfter = 7*time.Minute + time.Nanosecond
	requireExternalSearchProcessed(t, restarted, source, true)
	second := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if !hasNutrientRetryDelay(second, 7*time.Minute+time.Microsecond) || !second.Priority {
		t.Fatalf("second attempt ignored minimum retry hint or lost priority: %+v", second)
	}
	requireRetryCount(t, f, queued.ID, 2)
	makeNutrientRetryDue(t, f, queued.ID)
	requireExternalSearchProcessed(t, restarted, source, true)
	exhausted := requireSearch(t, restarted, inventoryOwner, product.ID, "found")
	if exhausted.NextAttemptAt != nil || exhausted.Priority || exhausted.ExternalResult == nil || exhausted.ExternalResult.Status != "unavailable" ||
		exhausted.CompositionVersionID == nil || *exhausted.CompositionVersionID != version.ID || calls != 3 {
		t.Fatalf("retry limit did not keep the last result: %+v, calls=%d", exhausted, calls)
	}
	requireRetryCount(t, f, queued.ID, 2)
	requireExternalSearchProcessed(t, restarted, source, false)
	manual, err := restarted.PrioritizeNutrientSearchWithSource(ctx, inventoryOwner, product.ID, source)
	if err != nil || manual.ID != queued.ID || manual.Status != "queued" || manual.NextAttemptAt != nil || !manual.Priority {
		t.Fatalf("failed to begin a fresh cycle after exhaustion: %+v: %v", manual, err)
	}
	requireRetryCount(t, f, queued.ID, 0)
	temporary.RetryAfter = 0
	requireExternalSearchProcessed(t, restarted, source, true)
	if retry := requireSearch(t, f.store, inventoryOwner, product.ID, "found"); !hasNutrientRetryDelay(retry, time.Minute) || calls != 4 {
		t.Fatalf("manual cycle did not have a fresh first retry: %+v, calls=%d", retry, calls)
	}
}

func TestAutomaticNutrientRetryDelay(t *testing.T) {
	for _, test := range []struct {
		retries int
		err     error
		want    time.Duration
	}{
		{0, &TemporaryNutrientSourceError{}, time.Minute},
		{1, &TemporaryNutrientSourceError{RetryAfter: time.Minute}, 5 * time.Minute},
		{2, &TemporaryNutrientSourceError{RetryAfter: 2 * time.Hour}, 0},
		{0, &TemporaryNutrientSourceError{Deferred: true, RetryAfter: 3 * time.Second}, 3 * time.Second},
		{1, &TemporaryNutrientSourceError{Deferred: true, RetryAfter: 2 * time.Minute}, 2 * time.Minute},
		{2, &TemporaryNutrientSourceError{Deferred: true, RetryAfter: time.Hour}, time.Hour},
		{2, &TemporaryNutrientSourceError{Deferred: true}, 0},
		{0, errors.New("permanent"), 0},
		{0, nil, 0},
	} {
		if got := automaticRetryDelay(test.err, test.retries); got != test.want {
			t.Fatalf("retry delay %d for %v = %s, want %s", test.retries, test.err, got, test.want)
		}
	}
}

func TestExternalNutrientSearchFinalOutcomesDoNotScheduleRetries(t *testing.T) {
	for _, test := range []struct {
		name   string
		result ExternalNutrientResult
		err    error
		status string
	}{
		{"permanent error", ExternalNutrientResult{}, errors.New("invalid source response"), "unavailable"},
		{"catalog miss", ExternalNutrientResult{Status: "not_found"}, nil, "not_found"},
		{"wrong product", ExternalNutrientResult{Status: "identity_mismatch"}, nil, "identity_mismatch"},
		{"no supported values", ExternalNutrientResult{Status: "no_supported_values"}, nil, "no_supported_values"},
		{"valid zero", testExternalFound(testExternalCandidate("fiber", 0)), nil, "found"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := openInventoryFixture(t)
			identity := testPackageIdentity()
			product := createReadingTestProduct(t, f, inventoryOwner, &identity)
			if _, err := f.store.PrioritizeNutrientSearch(t.Context(), inventoryOwner, product.ID); err != nil {
				t.Fatal(err)
			}
			source := testExternalNutrientSource{supported: []string{"iodine", "fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
				return test.result, test.err
			}}
			requireExternalSearchProcessed(t, f.store, source, true)
			status, missing := "no_local_evidence", []string{"fiber", "iodine"}
			if test.status == "found" {
				status, missing = "found", []string{"iodine"}
			}
			finished := requireSearch(t, f.store, inventoryOwner, product.ID, status)
			if finished.NextAttemptAt != nil || finished.ExternalResult == nil || finished.ExternalResult.Status != test.status ||
				!slices.Equal(finished.MissingNutrientCodes, missing) {
				t.Fatalf("unexpected terminal result: %+v", finished)
			}
			requireRetryCount(t, f, finished.ID, 0)
			requireExternalSearchProcessed(t, f.store, source, false)
		})
	}
}

func TestExternalNutrientSearchDoesNotSpendRetryOnCancellation(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	job, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil {
		t.Fatal(err)
	}
	source := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return ExternalNutrientResult{}, &TemporaryNutrientSourceError{}
	}}
	requireExternalSearchProcessed(t, f.store, source, true)
	makeNutrientRetryDue(t, f, job.ID)
	before := requireSearch(t, f.store, inventoryOwner, product.ID, "no_local_evidence")
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	source.lookup = func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		cancel()
		return ExternalNutrientResult{}, &TemporaryNutrientSourceError{Err: context.Canceled}
	}
	if processed, err := f.store.ProcessNextExternalNutrientSearch(workerCtx, source); processed || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled scheduled worker processed=%t: %v", processed, err)
	}
	if after := requireSearch(t, f.store, inventoryOwner, product.ID, "no_local_evidence"); !reflect.DeepEqual(after, before) {
		t.Fatalf("cancellation changed the saved schedule or evidence: %+v, want %+v", after, before)
	}
	requireRetryCount(t, f, job.ID, 1)

	restarted := NewStore(f.pool)
	requireExternalSearchProcessed(t, restarted, source, false)
	if _, err := f.pool.Exec(ctx, `UPDATE product_nutrient_searches
		SET claim_until=statement_timestamp()-interval '1 second' WHERE id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	source.lookup = func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return ExternalNutrientResult{}, &TemporaryNutrientSourceError{}
	}
	requireExternalSearchProcessed(t, restarted, source, true)
	after := requireSearch(t, f.store, inventoryOwner, product.ID, "no_local_evidence")
	if !hasNutrientRetryDelay(after, 5*time.Minute) {
		t.Fatalf("abandoned retry was consumed: %+v", after)
	}
	requireRetryCount(t, f, job.ID, 2)
}

func TestExternalNutrientSearchNewEvidenceFencesScheduledAttempt(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	job, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil {
		t.Fatal(err)
	}

	source := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return ExternalNutrientResult{}, &TemporaryNutrientSourceError{}
	}}
	requireExternalSearchProcessed(t, f.store, source, true)
	makeNutrientRetryDue(t, f, job.ID)
	var reading PackageReading
	source.lookup = func(lookupCtx context.Context, _ ProductIdentity) (ExternalNutrientResult, error) {
		readingInput := testPackageReading()
		readingInput.Panels = []packagelabel.Panel{{Side: "back", SourceURL: "https://example.test/label", Text: "На 100 г\nПищевые волокна: 0 г"}}
		var err error
		reading, err = f.store.RecordPackageReading(lookupCtx, inventoryOwner, "latest-label", product.ID, readingInput)
		if err != nil {
			t.Fatal(err)
		}
		return ExternalNutrientResult{}, &TemporaryNutrientSourceError{}
	}
	requireExternalSearchProcessed(t, f.store, source, true)
	requeued := requireSearch(t, f.store, inventoryOwner, product.ID, "queued")
	if requeued.ID != job.ID || requeued.NextAttemptAt != nil || requeued.ExternalResult != nil || len(requeued.MissingNutrientCodes) != 0 {
		t.Fatalf("stale attempt restored a cancelled schedule: %+v", requeued)
	}
	requireRetryCount(t, f, job.ID, 0)
	source.lookup = func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		t.Fatal("the new label already covers the supported nutrient")
		return ExternalNutrientResult{}, nil
	}
	requireExternalSearchProcessed(t, f.store, source, true)
	found := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if found.PackageReadingID == nil || *found.PackageReadingID != reading.ID || len(found.MissingNutrientCodes) != 0 ||
		found.NextAttemptAt != nil || found.ExternalResult != nil {
		t.Fatalf("recomputed local result did not include the zero from the label: %+v", found)
	}
}
