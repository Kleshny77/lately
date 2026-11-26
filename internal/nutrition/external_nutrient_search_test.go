package nutrition

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"lately/internal/packagelabel"
)

type testExternalNutrientSource struct {
	supported []string
	lookup    func(context.Context, ProductIdentity) (ExternalNutrientResult, error)
}

func (s testExternalNutrientSource) Name() string                 { return "open_food_facts" }
func (s testExternalNutrientSource) SupportedNutrients() []string { return s.supported }
func (s testExternalNutrientSource) Lookup(ctx context.Context, identity ProductIdentity) (ExternalNutrientResult, error) {
	return s.lookup(ctx, identity)
}

func testExternalCandidate(code string, amount int64) ExternalNutrientCandidate {
	return ExternalNutrientCandidate{NutrientCode: code, AmountMilli: amount, Unit: "g", BasisMilli: 100_000, BasisUnit: "g"}
}

func testExternalFound(candidates ...ExternalNutrientCandidate) ExternalNutrientResult {
	return ExternalNutrientResult{Status: "found", SourceURL: "https://world.openfoodfacts.example.test/product", Nutrients: candidates}
}

func requireExternalSearchProcessed(t *testing.T, store *Store, source ExternalNutrientSource, want bool) {
	t.Helper()
	processed, err := store.ProcessNextExternalNutrientSearch(t.Context(), source)
	if err != nil || processed != want {
		t.Fatalf("external search processed=%t, want %t: %v", processed, want, err)
	}
}

func TestExternalNutrientSearchOnlyFillsGaps(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	composition, err := f.store.RecordProductComposition(ctx, inventoryOwner, product.ID, ProductCompositionInput{
		SourceURL: "https://example.test/confirmed", Nutrients: []ProductNutrientInput{
			{NutrientCode: "protein", AmountMilli: new(int64(0)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
			{NutrientCode: "iron", Range: &ProductNutrientRange{MinMilli: 1, MaxMilli: 3}, Unit: "mg", BasisMilli: 100_000, BasisUnit: "g"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	reading := testPackageReading()
	reading.Panels = []packagelabel.Panel{{Side: "back", SourceURL: "https://example.test/label",
		Text: "На 100 г\nПищевые волокна: 4 г\nЙод: не указан"}}
	packageReading, err := f.store.RecordPackageReading(ctx, inventoryOwner, "label", product.ID, reading)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotRecoveryRehearsal(t, f.pool)
	job, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	source := testExternalNutrientSource{supported: []string{"protein", "iron", "fiber", "iodine"}, lookup: func(_ context.Context, got ProductIdentity) (ExternalNutrientResult, error) {
		calls++
		if !reflect.DeepEqual(&got, product.Identity) {
			t.Fatalf("source received the wrong product identity: %+v", got)
		}
		return testExternalFound(testExternalCandidate("protein", 6_000), testExternalCandidate("iron", 10),
			testExternalCandidate("fiber", 2_000), testExternalCandidate("iodine", 0), testExternalCandidate("unknown_code", 100)), nil
	}}
	requireExternalSearchProcessed(t, f.store, source, true)
	found := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	want := testExternalFound(testExternalCandidate("iodine", 0))
	want.Source = source.Name()
	if calls != 1 || found.ID != job.ID || found.CompositionVersionID == nil || *found.CompositionVersionID != composition.ID ||
		found.PackageReadingID == nil || *found.PackageReadingID != packageReading.ID || !reflect.DeepEqual(found.ExternalResult, &want) {
		t.Fatalf("search did not preserve local sources and fill only gaps: %+v, calls=%d", found, calls)
	}
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, f.pool))
	if _, err := f.store.NutrientSearch(ctx, "other-owner", product.ID); !errors.Is(err, ErrNutrientSearchNotFound) {
		t.Fatalf("external result read by another account: %v", err)
	}
	requireExternalSearchProcessed(t, f.store, source, false)
}

func TestExternalNutrientSearchRetriesUnavailableLegacyFound(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	version := prepareProteinComposition(t, f, product, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(5000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	if _, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID); err != nil {
		t.Fatal(err)
	}
	requireSearchProcessed(t, f.store, true)
	legacy := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if prior, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID); err != nil || !reflect.DeepEqual(prior, legacy) {
		t.Fatalf("local-only manual search changed legacy found: %+v: %v", prior, err)
	}
	source := testExternalNutrientSource{supported: []string{"protein", "fiber"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return ExternalNutrientResult{}, context.DeadlineExceeded
	}}
	queued, err := f.store.PrioritizeNutrientSearchWithSource(ctx, inventoryOwner, product.ID, source)
	if err != nil || queued.ID != legacy.ID || queued.Status != "queued" || !queued.Priority {
		t.Fatalf("external search did not requeue an incomplete legacy product: %+v: %v", queued, err)
	}
	requireExternalSearchProcessed(t, f.store, source, true)
	found := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if found.CompositionVersionID == nil || *found.CompositionVersionID != version.ID ||
		!reflect.DeepEqual(found.ExternalResult, &ExternalNutrientResult{Source: source.Name(), Status: "unavailable"}) {
		t.Fatalf("external unavailability erased the local composition: %+v", found)
	}
	queued, err = f.store.PrioritizeNutrientSearchWithSource(ctx, inventoryOwner, product.ID, source)
	if err != nil || queued.ID != legacy.ID || queued.Status != "queued" || !queued.Priority ||
		queued.CompositionVersionID != nil || queued.ExternalResult != nil {
		t.Fatalf("manual retry did not reset the temporarily unavailable result: %+v: %v", queued, err)
	}
	source.lookup = func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return testExternalFound(testExternalCandidate("protein", 10_000)), nil
	}
	requireExternalSearchProcessed(t, f.store, source, true)
	found = requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if found.ExternalResult == nil || found.ExternalResult.Status != "no_additional_values" || len(found.ExternalResult.Nutrients) != 0 {
		t.Fatalf("duplicate external values escaped as candidates: %+v", found)
	}
	if same, err := f.store.PrioritizeNutrientSearchWithSource(ctx, inventoryOwner, product.ID, source); err != nil || !reflect.DeepEqual(same, found) {
		t.Fatalf("resolved external search changed on replay: %+v: %v", same, err)
	}
}

func TestExternalNutrientSearchSkipsCompleteOrIneligibleProducts(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	complete := createReadingTestProduct(t, f, inventoryOwner, &identity)
	prepareProteinComposition(t, f, complete, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(5000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	missingBrand := createReadingTestProduct(t, f, inventoryOwner, &ProductIdentity{GTIN: "5901234123457"})
	liquid := searchTestIdentity("Тестовый напиток")
	liquid.GTIN, liquid.Variant.PackageUnit = "012345678905", "ml"
	liquidProduct := createReadingTestProduct(t, f, inventoryOwner, liquid)
	noGTIN := createReadingTestProduct(t, f, inventoryOwner, searchTestIdentity("Без штрихкода"))
	source := testExternalNutrientSource{supported: []string{"protein"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		t.Fatal("source called for a covered or ineligible product")
		return ExternalNutrientResult{}, nil
	}}
	for _, product := range []Product{complete, missingBrand, liquidProduct, noGTIN} {
		if _, err := f.store.PrioritizeNutrientSearchWithSource(ctx, inventoryOwner, product.ID, source); err != nil {
			t.Fatal(err)
		}
		requireExternalSearchProcessed(t, f.store, source, true)
		status := "no_local_evidence"
		if product.ID == complete.ID {
			status = "found"
		}
		job := requireSearch(t, f.store, inventoryOwner, product.ID, status)
		if job.ExternalResult != nil {
			t.Fatalf("skipped source generated an external result: %+v", job)
		}
		if product.ID == complete.ID {
			if same, err := f.store.PrioritizeNutrientSearchWithSource(ctx, inventoryOwner, product.ID, source); err != nil ||
				!reflect.DeepEqual(same, job) {
				t.Fatalf("complete legacy result got requeued: %+v: %v", same, err)
			}
		}
	}
}

func TestExternalNutrientSearchRequeueFencesInflightResponse(t *testing.T) {
	f := openInventoryFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	queued, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	stale := testExternalNutrientSource{supported: []string{"fiber", "protein"}, lookup: func(lookupContext context.Context, _ ProductIdentity) (ExternalNutrientResult, error) {
		close(started)
		select {
		case <-release:
			return testExternalFound(testExternalCandidate("fiber", 1_000)), nil
		case <-lookupContext.Done():
			return ExternalNutrientResult{}, lookupContext.Err()
		}
	}}
	go func() {
		_, err := f.store.ProcessNextExternalNutrientSearch(ctx, stale)
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// Both workers must see a committed lease and skip it while Lookup waits.
	restarted := NewStore(f.pool)
	if processed, err := restarted.ProcessNextExternalNutrientSearch(ctx, stale); err != nil || processed {
		t.Fatalf("second external worker reused a lease: processed=%t: %v", processed, err)
	}
	if processed, err := restarted.ProcessNextNutrientSearch(ctx); err != nil || processed {
		t.Fatalf("local worker reused an external lease: processed=%t: %v", processed, err)
	}
	var active bool
	err = f.pool.QueryRow(ctx, `SELECT claim_token IS NOT NULL AND claim_until > statement_timestamp()
		FROM product_nutrient_searches WHERE id=$1`, queued.ID).Scan(&active)
	if err != nil || !active {
		t.Fatalf("source call began without a committed active lease: %t: %v", active, err)
	}

	// This writer must finish before the remote callback returns. Its requeue
	// would wait on a search row if the worker held a transaction during Lookup.
	version, err := f.store.RecordProductComposition(ctx, inventoryOwner, product.ID, ProductCompositionInput{
		SourceURL: "https://example.test/new-composition", Nutrients: []ProductNutrientInput{
			{NutrientCode: "protein", AmountMilli: new(int64(12000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
		},
	})
	if err != nil {
		t.Fatalf("saving a source blocked during Lookup: %v", err)
	}
	fresh := testExternalNutrientSource{supported: stale.supported, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return testExternalFound(testExternalCandidate("fiber", 2_000)), nil
	}}
	requireExternalSearchProcessed(t, restarted, fresh, true)
	found := requireSearch(t, restarted, inventoryOwner, product.ID, "found")
	if found.ID != queued.ID || found.CompositionVersionID == nil || *found.CompositionVersionID != version.ID ||
		found.ExternalResult == nil || len(found.ExternalResult.Nutrients) != 1 || found.ExternalResult.Nutrients[0].AmountMilli != 2_000 {
		t.Fatalf("the renewed search did not use current evidence: %+v", found)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if same := requireSearch(t, f.store, inventoryOwner, product.ID, "found"); !reflect.DeepEqual(same, found) {
		t.Fatalf("stale response replaced new search: %+v", same)
	}
}

func TestExternalNutrientSearchReclaimsAnExpiredCancellation(t *testing.T) {
	f := openInventoryFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	job, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil {
		t.Fatal(err)
	}
	cancelledContext, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	started := make(chan struct{})
	done := make(chan error, 1)
	source := testExternalNutrientSource{supported: []string{"fiber"}, lookup: func(lookupContext context.Context, _ ProductIdentity) (ExternalNutrientResult, error) {
		close(started)
		<-lookupContext.Done()
		return ExternalNutrientResult{}, lookupContext.Err()
	}}
	go func() {
		_, err := f.store.ProcessNextExternalNutrientSearch(cancelledContext, source)
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var abandoned string
	if err := f.pool.QueryRow(ctx, "SELECT claim_token::text FROM product_nutrient_searches WHERE id=$1", job.ID).Scan(&abandoned); err != nil {
		t.Fatal(err)
	}
	stopWorker()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled worker returned %v", err)
	}
	requireSearch(t, f.store, inventoryOwner, product.ID, "queued")
	requireExternalSearchProcessed(t, f.store, source, false)
	// Advance only the synthetic lease to test recovery without waiting.
	if _, err := f.pool.Exec(ctx, `UPDATE product_nutrient_searches SET claim_until=statement_timestamp()-interval '1 second' WHERE id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	source.lookup = func(lookupContext context.Context, _ ProductIdentity) (ExternalNutrientResult, error) {
		var recovered string
		if err := f.pool.QueryRow(lookupContext, "SELECT claim_token::text FROM product_nutrient_searches WHERE id=$1", job.ID).Scan(&recovered); err != nil ||
			recovered == "" || recovered == abandoned {
			t.Fatalf("reclaimed job reused the abandoned token: %q: %v", recovered, err)
		}
		return testExternalFound(testExternalCandidate("fiber", 0)), nil
	}
	requireExternalSearchProcessed(t, NewStore(f.pool), source, true)
	found := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if found.ID != job.ID || found.PackageReadingID != nil || found.CompositionVersionID != nil ||
		found.ExternalResult == nil || len(found.ExternalResult.Nutrients) != 1 || found.ExternalResult.Nutrients[0].AmountMilli != 0 {
		t.Fatalf("valid external zero alone did not make the job found: %+v", found)
	}
	var clear bool
	err = f.pool.QueryRow(ctx, "SELECT claim_token IS NULL AND claim_until IS NULL FROM product_nutrient_searches WHERE id=$1", job.ID).Scan(&clear)
	if err != nil || !clear {
		t.Fatalf("finished job held the claim: %t: %v", clear, err)
	}
}

func TestExternalNutrientProjectionRejectsInvalidProvenance(t *testing.T) {
	supported := []string{"fiber"}
	for _, test := range []struct {
		supplied ExternalNutrientResult
		status   string
	}{
		{ExternalNutrientResult{Status: "found", Nutrients: []ExternalNutrientCandidate{testExternalCandidate("fiber", 1)}}, "unavailable"},
		{testExternalFound(testExternalCandidate("fiber", -20)), "no_supported_values"},
		{ExternalNutrientResult{Status: "identity_mismatch", Nutrients: []ExternalNutrientCandidate{testExternalCandidate("fiber", 1)}}, "identity_mismatch"},
		{ExternalNutrientResult{Status: "not_found"}, "not_found"},
		{ExternalNutrientResult{Status: "no_supported_values"}, "no_supported_values"},
	} {
		result := projectExternalNutrients("open_food_facts", supported, nil, test.supplied, nil)
		if result.Source != "open_food_facts" || result.Status != test.status || len(result.Nutrients) != 0 {
			t.Fatalf("projection for %+v = %+v, want %s", test.supplied, result, test.status)
		}
	}
}
