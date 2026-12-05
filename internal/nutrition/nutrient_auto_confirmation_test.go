package nutrition

import (
	"context"
	"reflect"
	"testing"
	"time"
)

type testOfficialNutrientSource struct{ testExternalNutrientSource }

func (testOfficialNutrientSource) Name() string                { return "test_official_label" }
func (testOfficialNutrientSource) ProvidesOfficialLabel() bool { return true }

type testAlternativeOfficialNutrientSource struct{ testOfficialNutrientSource }

func (testAlternativeOfficialNutrientSource) Name() string { return "other_test_official_label" }

func TestNutrientAutoConfirmationWaitsForScheduledOfficialComparison(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	if _, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID); err != nil {
		t.Fatal(err)
	}
	first := testOfficialNutrientSource{testExternalNutrientSource{supported: []string{"fat"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return ExternalNutrientResult{Status: "found", OfficialLabel: true, SourceURL: "https://example.test/first",
			Nutrients: []ExternalNutrientCandidate{testExternalCandidate("fat", 0)}}, nil
	}}}
	var calls int
	second := testAlternativeOfficialNutrientSource{testOfficialNutrientSource{testExternalNutrientSource{supported: []string{"fat"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		calls++
		if calls == 1 {
			return ExternalNutrientResult{}, &TemporaryNutrientSourceError{RetryAfter: time.Minute}
		}
		return ExternalNutrientResult{Status: "found", OfficialLabel: true, SourceURL: "https://example.test/second",
			Nutrients: []ExternalNutrientCandidate{testExternalCandidate("fat", 100)}}, nil
	}}}}
	requireNutrientPass(t, f.store, true, first, second)
	pending := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if pending.CompositionVersionID != nil || pending.NextAttemptAt == nil || !reflect.DeepEqual(pending.MissingNutrientCodes, []string{"fat"}) {
		t.Fatalf("first candidate was confirmed before the official retry: %+v", pending)
	}
	advanceNutrientSourceDue(t, f, pending.ID, second.Name())
	requireNutrientPass(t, NewStore(f.pool), true, first, second)
	conflicted := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if calls != 2 || conflicted.CompositionVersionID != nil || conflicted.NextAttemptAt != nil ||
		!reflect.DeepEqual(conflicted.MissingNutrientCodes, []string{"fat"}) {
		t.Fatalf("conflicting official numbers became a confirmed amount: %+v, calls=%d", conflicted, calls)
	}
}

func TestNutrientAutoConfirmationResumesOfficialCheckpoint(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	previous, err := f.store.RecordProductComposition(ctx, inventoryOwner, product.ID, ProductCompositionInput{
		SourceURL: "https://example.test/confirmed",
		Nutrients: []ProductNutrientInput{
			{NutrientCode: "protein", AmountMilli: new(int64(8000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
			{NutrientCode: "carbohydrate", Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	suggestion := testExternalNutrientSource{supported: []string{"fat"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		guessed := testExternalFound(testExternalCandidate("fat", 500))
		guessed.OfficialLabel = true
		return guessed, nil
	}}
	if _, err := f.store.PrioritizeNutrientSearchWithSource(ctx, inventoryOwner, product.ID, suggestion); err != nil {
		t.Fatal(err)
	}
	requireExternalSearchProcessed(t, f.store, suggestion, true)
	found := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if found.CompositionVersionID == nil || *found.CompositionVersionID != previous.ID {
		t.Fatalf("an untrusted adapter could confirm its own suggestion: %+v", found)
	}
	var calls int
	official := testOfficialNutrientSource{testExternalNutrientSource{supported: []string{"fat"}, lookup: func(_ context.Context, got ProductIdentity) (ExternalNutrientResult, error) {
		calls++
		if !reflect.DeepEqual(&got, product.Identity) {
			t.Fatalf("official provider received different packaging: %+v", got)
		}
		return ExternalNutrientResult{Status: "found", OfficialLabel: true, SourceURL: "https://example.test/official",
			Nutrients: []ExternalNutrientCandidate{testExternalCandidate("fat", 0)}}, nil
	}}}
	if job, err := f.store.PrioritizeNutrientSearchWithSource(ctx, inventoryOwner, product.ID, suggestion, official); err != nil ||
		job.ID != found.ID || job.Status != "queued" {
		t.Fatalf("unverified coverage blocked the newly enabled official provider: %+v, %v", job, err)
	}

	configured := configuredNutrientSources([]ExternalNutrientSource{suggestion, official})
	abandoned, err := f.store.claimNutrientSearch(ctx, configured)
	if err != nil || abandoned.token == "" {
		t.Fatalf("claim = %+v, %v", abandoned, err)
	}
	if err := f.store.checkpointNutrientSources(ctx, abandoned, configured); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE product_nutrient_searches
		SET claim_until=statement_timestamp()-interval '1 second' WHERE id=$1`, found.ID); err != nil {
		t.Fatal(err)
	}
	restarted := NewStore(f.pool)
	if processed, err := restarted.ProcessNextExternalNutrientSearch(ctx, suggestion, official); err != nil || !processed {
		t.Fatalf("resume processed=%t: %v", processed, err)
	}
	newState := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if newState.ID != found.ID || newState.CompositionVersionID == nil || *newState.CompositionVersionID == previous.ID || calls != 1 {
		t.Fatalf("stored evidence was lost or fetched twice: search=%+v, calls=%d", newState, calls)
	}
	latest, err := f.store.ProductComposition(ctx, inventoryOwner, product.ID, *newState.CompositionVersionID)
	if err != nil || len(latest.Nutrients) != 3 {
		t.Fatalf("new composition did not preserve the full snapshot: %+v, %v", latest, err)
	}
	carbohydrate, fat, protein := latest.Nutrients[0], latest.Nutrients[1], latest.Nutrients[2]
	if carbohydrate.NutrientCode != "carbohydrate" || carbohydrate.AmountMilli != nil || carbohydrate.SourceURL != previous.SourceURL ||
		fat.NutrientCode != "fat" || fat.AmountMilli == nil || *fat.AmountMilli != 0 || fat.SourceURL != "https://example.test/official" ||
		protein.NutrientCode != "protein" || protein.AmountMilli == nil || *protein.AmountMilli != 8000 || protein.SourceURL != previous.SourceURL {
		t.Fatalf("prior values, unknown quantities or source URLs changed: %+v", latest.Nutrients)
	}
	if _, err := f.store.finishNutrientClaim(ctx, abandoned, configured); err != nil {
		t.Fatal(err)
	}
	if after := requireSearch(t, f.store, inventoryOwner, product.ID, "found"); !reflect.DeepEqual(after, newState) {
		t.Fatalf("stale worker replaced the recovered result: %+v", after)
	}
	if processed, err := restarted.ProcessNextExternalNutrientSearch(ctx, suggestion, official); err != nil || processed {
		t.Fatalf("finished job ran again: processed=%t, %v", processed, err)
	}
	var versions int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM food_product_composition_versions WHERE product_id=$1`,
		product.ID).Scan(&versions); err != nil || versions != 2 {
		t.Fatalf("retries created duplicate versions: %d, %v", versions, err)
	}
}

type testLegacyOfficialNutrientSource struct{ testExternalNutrientSource }

func (testLegacyOfficialNutrientSource) Name() string { return "test_official_label" }

func TestNutrientAutoConfirmationRechecksLegacyOfficialCandidate(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	if _, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID); err != nil {
		t.Fatal(err)
	}
	supplied := testExternalNutrientSource{supported: []string{"fat"}, lookup: func(context.Context, ProductIdentity) (ExternalNutrientResult, error) {
		return ExternalNutrientResult{Status: "found", OfficialLabel: true, SourceURL: "https://example.test/official",
			Nutrients: []ExternalNutrientCandidate{testExternalCandidate("fat", 0)}}, nil
	}}
	requireExternalSearchProcessed(t, f.store, testLegacyOfficialNutrientSource{supplied}, true)
	before := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if before.CompositionVersionID != nil {
		t.Fatalf("legacy result was silently upgraded to a confirmation: %+v", before)
	}
	official := testOfficialNutrientSource{supplied}
	requireExternalSearchProcessed(t, f.store, official, false)
	job, err := f.store.PrioritizeNutrientSearchWithSource(ctx, inventoryOwner, product.ID, official)
	if err != nil || job.ID != before.ID || job.Status != "queued" {
		t.Fatalf("manual request could not recheck saved candidate: %+v, %v", job, err)
	}
	requireExternalSearchProcessed(t, f.store, official, true)
	after := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if after.CompositionVersionID == nil {
		t.Fatalf("recheck did not confirm the verified result: %+v", after)
	}
}

func TestNutrientAutoConfirmationFencesOfficialResponseAfterManualEdit(t *testing.T) {
	f := openInventoryFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	if _, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	official := testOfficialNutrientSource{testExternalNutrientSource{supported: []string{"fat"}, lookup: func(ctx context.Context, _ ProductIdentity) (ExternalNutrientResult, error) {
		close(started)
		select {
		case <-release:
			return ExternalNutrientResult{Status: "found", OfficialLabel: true, SourceURL: "https://example.test/official",
				Nutrients: []ExternalNutrientCandidate{testExternalCandidate("fat", 0)}}, nil
		case <-ctx.Done():
			return ExternalNutrientResult{}, ctx.Err()
		}
	}}}
	go func() {
		_, err := f.store.ProcessNextExternalNutrientSearch(ctx, official)
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if processed, err := NewStore(f.pool).ProcessNextNutrientSearch(ctx); err != nil || processed {
		t.Fatalf("another worker used an active lease: processed=%t, %v", processed, err)
	}
	manual, err := f.store.RecordProductComposition(ctx, inventoryOwner, product.ID, ProductCompositionInput{
		SourceURL: "https://example.test/manual",
		Nutrients: []ProductNutrientInput{
			{NutrientCode: "fat", AmountMilli: new(int64(1200)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	requireExternalSearchProcessed(t, NewStore(f.pool), official, true)
	found := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if found.CompositionVersionID == nil || *found.CompositionVersionID != manual.ID {
		t.Fatalf("an outdated lookup overwrote manual evidence: %+v", found)
	}
}
