package nutrition

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"lately/internal/packagelabel"
)

func searchTestIdentity(name string) *ProductIdentity {
	return &ProductIdentity{Variant: &ProductVariant{
		Brand: "Тестовая марка", Name: name, PackageQuantityMilli: 300_000, PackageUnit: "g",
	}}
}

func searchTestReceipt(number string, purchasedAt time.Time, identities ...*ProductIdentity) CreateReceipt {
	input := CreateReceipt{FiscalIdentity: FiscalReceiptIdentity{FN: "1", FD: number, FP: "3"}, PurchasedAt: purchasedAt}
	for _, identity := range identities {
		input.Items = append(input.Items, ReceiptItem{Name: "Тестовая покупка", QuantityMilli: 1000, QuantityUnit: "piece", Identity: identity})
	}
	return input
}

func requireSearch(t *testing.T, store *Store, account, productID, status string) NutrientSearch {
	t.Helper()
	search, err := store.NutrientSearch(t.Context(), account, productID)
	if err != nil || search.ID == "" || search.ProductID != productID || search.Status != status || search.QueuedAt.IsZero() || search.UpdatedAt.IsZero() {
		t.Fatalf("search for %s = %+v, want %s: %v", productID, search, status, err)
	}
	return search
}

func requireSearchProcessed(t *testing.T, store *Store, want bool) {
	t.Helper()
	processed, err := store.ProcessNextNutrientSearch(t.Context())
	if err != nil || processed != want {
		t.Fatalf("search processed=%t, want %t: %v", processed, want, err)
	}
}

func TestNutrientSearchStartsWithPurchaseAndKeepsOneJob(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	firstIdentity, secondIdentity, futureIdentity := searchTestIdentity("Первый"), searchTestIdentity("Второй"), searchTestIdentity("Будущий")
	first := createReadingTestProduct(t, f, inventoryOwner, firstIdentity)
	second := createReadingTestProduct(t, f, inventoryOwner, secondIdentity)
	future := createReadingTestProduct(t, f, inventoryOwner, futureIdentity)
	empty := createReadingTestProduct(t, f, inventoryOwner, nil)
	foreign := createReadingTestProduct(t, f, "other-owner", firstIdentity)
	for _, product := range []Product{first, second, future, empty, foreign} {
		if _, err := f.store.NutrientSearch(ctx, inventoryOwner, product.ID); !errors.Is(err, ErrNutrientSearchNotFound) {
			t.Fatalf("catalog alone queued a search: %v", err)
		}
	}
	if _, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, empty.ID); !errors.Is(err, ErrNutrientSearchNeedsIdentity) {
		t.Fatalf("unidentified product was accepted for direct search: %v", err)
	}
	if _, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, foreign.ID); !errors.Is(err, ErrProductNotFound) {
		t.Fatalf("foreign product can be queued: %v", err)
	}

	past := time.Now().Add(-time.Hour)
	input := searchTestReceipt("1", past, firstIdentity, firstIdentity, nil, searchTestIdentity("Без карточки"))
	receipt, created, err := f.store.CreateReceipt(ctx, inventoryOwner, input)
	if err != nil || !created || len(receipt.Items) != 4 || receipt.Items[0].ProductID == nil || receipt.Items[3].ProductID != nil {
		t.Fatalf("confirmed purchase = %+v created=%t: %v", receipt, created, err)
	}
	original := requireSearch(t, f.store, inventoryOwner, first.ID, "queued")
	if original.Priority {
		t.Fatalf("purchased product started prioritized: %+v", original)
	}
	if got, created, err := f.store.CreateReceipt(ctx, inventoryOwner, input); err != nil || created || !reflect.DeepEqual(got, receipt) {
		t.Fatalf("replayed receipt = %+v created=%t: %v", got, created, err)
	}
	if _, _, err := f.store.CreateReceipt(ctx, inventoryOwner, searchTestReceipt("2", past, firstIdentity)); err != nil {
		t.Fatal(err)
	}
	if got := requireSearch(t, f.store, inventoryOwner, first.ID, "queued"); !reflect.DeepEqual(got, original) {
		t.Fatalf("repeat purchase changed the job: %+v", got)
	}

	if _, _, err := f.store.CreateReceipt(ctx, inventoryOwner, searchTestReceipt("3", past, secondIdentity)); err != nil {
		t.Fatal(err)
	}
	ordinarySecond := requireSearch(t, f.store, inventoryOwner, second.ID, "queued")
	promoted, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, second.ID)
	if err != nil || promoted.ID != ordinarySecond.ID || !promoted.Priority || !promoted.QueuedAt.Equal(ordinarySecond.QueuedAt) {
		t.Fatalf("priority did not raise the same job: %+v: %v", promoted, err)
	}
	if _, created, err := f.store.ReceiveStockLot(ctx, inventoryOwner, ReceiveStockLot{ReceiptID: receipt.ID, ItemPosition: 1}); err != nil || !created {
		t.Fatalf("lot confirmation created=%t: %v", created, err)
	}
	if got := requireSearch(t, f.store, inventoryOwner, first.ID, "queued"); !reflect.DeepEqual(got, original) {
		t.Fatalf("lot confirmation changed an existing job: %+v", got)
	}

	futureReceipt, created, err := f.store.CreateReceipt(ctx, inventoryOwner, searchTestReceipt("4", time.Now().Add(time.Hour), futureIdentity))
	if err != nil || !created {
		t.Fatalf("future receipt created=%t: %v", created, err)
	}
	if _, err := f.store.NutrientSearch(ctx, inventoryOwner, future.ID); !errors.Is(err, ErrNutrientSearchNotFound) {
		t.Fatalf("future receipt queued a search: %v", err)
	}
	if _, _, err := f.store.ReceiveStockLot(ctx, inventoryOwner, ReceiveStockLot{ReceiptID: futureReceipt.ID, ItemPosition: 1}); !errors.Is(err, ErrReceiptInFuture) {
		t.Fatalf("future lot was accepted: %v", err)
	}
	if _, err := f.store.NutrientSearch(ctx, "other-owner", first.ID); !errors.Is(err, ErrNutrientSearchNotFound) {
		t.Fatalf("foreign search was readable: %v", err)
	}
	other, err := f.store.PrioritizeNutrientSearch(ctx, "other-owner", foreign.ID)
	if err != nil || other.ID == original.ID {
		t.Fatalf("another account did not get an independent job: %+v: %v", other, err)
	}
	restarted := NewStore(f.pool)
	requireSearchProcessed(t, restarted, true)
	requireSearch(t, restarted, inventoryOwner, second.ID, "no_local_evidence")
	requireSearch(t, restarted, inventoryOwner, first.ID, "queued")
	requireSearchProcessed(t, restarted, true)
	requireSearch(t, restarted, "other-owner", foreign.ID, "no_local_evidence")
	requireSearchProcessed(t, restarted, true)
	requireSearch(t, restarted, inventoryOwner, first.ID, "no_local_evidence")
	requireSearchProcessed(t, restarted, false)
}

func TestNutrientSearchUsesLatestSourcesAndRequeuesExistingJob(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	baseTime := time.Now().Add(-time.Hour).Truncate(time.Minute)
	oldComposition := prepareProteinComposition(t, f, product, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(1000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	unknownComposition := prepareProteinComposition(t, f, product, ProductNutrientInput{
		NutrientCode: "protein", Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	for id, recorded := range map[string]time.Time{oldComposition.ID: baseTime, unknownComposition.ID: baseTime.Add(time.Minute)} {
		if _, err := f.pool.Exec(ctx, `UPDATE food_product_composition_versions SET recorded_at=$2 WHERE id=$1`, id, recorded); err != nil {
			t.Fatal(err)
		}
	}
	knownInput := testPackageReading()
	oldPackage, err := f.store.RecordPackageReading(ctx, inventoryOwner, "old-reading", product.ID, knownInput)
	if err != nil {
		t.Fatal(err)
	}
	unknownInput := testPackageReading()
	unknownInput.PackageRevision = "Промежуточная редакция"
	unknownInput.Panels = []packagelabel.Panel{{Side: "front", SourceURL: "https://example.test/front", Text: "Беречь от солнца."}}
	unknownPackage, err := f.store.RecordPackageReading(ctx, inventoryOwner, "unknown-reading", product.ID, unknownInput)
	if err != nil {
		t.Fatal(err)
	}
	for id, recorded := range map[string]time.Time{oldPackage.ID: baseTime, unknownPackage.ID: baseTime.Add(time.Minute)} {
		if _, err := f.pool.Exec(ctx, `UPDATE product_package_readings SET recorded_at=$2 WHERE id=$1`, id, recorded); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.store.NutrientSearch(ctx, inventoryOwner, product.ID); !errors.Is(err, ErrNutrientSearchNotFound) {
		t.Fatalf("evidence without a purchase implicitly queued a search: %v", err)
	}
	original, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil || original.Status != "queued" || !original.Priority {
		t.Fatalf("manual start = %+v: %v", original, err)
	}
	requireSearchProcessed(t, f.store, true)
	missing := requireSearch(t, f.store, inventoryOwner, product.ID, "no_local_evidence")
	if missing.CompositionVersionID != nil || missing.PackageReadingID != nil {
		t.Fatalf("older evidence was substituted for an unknown latest source: %+v", missing)
	}

	promoted, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID)
	if err != nil || promoted.Status != "queued" || !promoted.Priority || promoted.ID != original.ID {
		t.Fatalf("no evidence could not be retried: %+v: %v", promoted, err)
	}
	knownInput.PackageRevision = "Последняя редакция"
	latestPackage, err := f.store.RecordPackageReading(ctx, inventoryOwner, "known-reading", product.ID, knownInput)
	if err != nil {
		t.Fatal(err)
	}
	if got := requireSearch(t, f.store, inventoryOwner, product.ID, "queued"); !reflect.DeepEqual(got, promoted) {
		t.Fatalf("adding evidence changed the old queued time or priority: %+v", got)
	}
	requireSearchProcessed(t, f.store, true)
	confirmedFromPackage := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if confirmedFromPackage.CompositionVersionID == nil || *confirmedFromPackage.CompositionVersionID == unknownComposition.ID ||
		confirmedFromPackage.PackageReadingID == nil || *confirmedFromPackage.PackageReadingID != latestPackage.ID {
		t.Fatalf("the latest exact package did not fill the unknown composition: %+v", confirmedFromPackage)
	}
	fromLabel, err := f.store.ProductComposition(ctx, inventoryOwner, product.ID, *confirmedFromPackage.CompositionVersionID)
	if err != nil || len(fromLabel.Nutrients) != 1 || fromLabel.Nutrients[0].AmountMilli == nil ||
		*fromLabel.Nutrients[0].AmountMilli != 12_000 || fromLabel.Nutrients[0].SourceURL != latestPackage.Panels[1].SourceURL {
		t.Fatalf("confirmation without external providers lost the label evidence: %+v, %v", fromLabel, err)
	}
	knownRange := prepareProteinComposition(t, f, product, ProductNutrientInput{
		NutrientCode: "protein", Range: &ProductNutrientRange{MinMilli: 0, MaxMilli: 3000},
		Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	queued := requireSearch(t, f.store, inventoryOwner, product.ID, "queued")
	if queued.ID != original.ID || queued.CompositionVersionID != nil || queued.PackageReadingID != nil {
		t.Fatalf("new accepted composition did not invalidate old pointers: %+v", queued)
	}
	requireSearchProcessed(t, f.store, true)
	found := requireSearch(t, f.store, inventoryOwner, product.ID, "found")
	if found.ID != original.ID || found.CompositionVersionID == nil || *found.CompositionVersionID != knownRange.ID ||
		found.PackageReadingID == nil || *found.PackageReadingID != latestPackage.ID {
		t.Fatalf("new results did not preserve separate sources: %+v", found)
	}
	if same, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, product.ID); err != nil || !reflect.DeepEqual(same, found) {
		t.Fatalf("found search changed on manual request: %+v: %v", same, err)
	}
	if _, err := f.store.RecordPackageReading(ctx, inventoryOwner, "known-reading", product.ID, knownInput); err != nil {
		t.Fatal(err)
	}
	if same := requireSearch(t, f.store, inventoryOwner, product.ID, "found"); !reflect.DeepEqual(same, found) {
		t.Fatalf("replayed package read disturbed the found job: %+v", same)
	}
}

func TestNutrientSearchRollsBackReceiptAndLotWhenEnqueueFails(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := searchTestIdentity("Тестовый продукт")
	product := createReadingTestProduct(t, f, inventoryOwner, identity)
	past := time.Now().Add(-time.Hour)
	legacyReceipt, created, err := createReceiptBeforeNutrientSearch(ctx, f.store, inventoryOwner, searchTestReceipt("1", past, identity))
	if err != nil || !created {
		t.Fatalf("seed legacy purchase created=%t: %v", created, err)
	}
	before := snapshotRecoveryRehearsal(t, f.pool)
	if _, err := f.pool.Exec(ctx, "ALTER TABLE product_nutrient_searches ADD CONSTRAINT reject_test_queue CHECK (false)"); err != nil {
		t.Fatal(err)
	}
	receipt := searchTestReceipt("2", past, identity)
	if saved, created, err := f.store.CreateReceipt(ctx, inventoryOwner, receipt); err == nil || created || saved.ID != "" {
		t.Fatalf("purchase succeeded when enqueue failed: %+v created=%t: %v", saved, created, err)
	}
	receive := ReceiveStockLot{ReceiptID: legacyReceipt.ID, ItemPosition: 1}
	if lot, created, err := f.store.ReceiveStockLot(ctx, inventoryOwner, receive); err == nil || created || lot.ID != "" {
		t.Fatalf("lot succeeded when enqueue failed: %+v created=%t: %v", lot, created, err)
	}
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, f.pool))
	if _, err := f.store.NutrientSearch(ctx, inventoryOwner, product.ID); !errors.Is(err, ErrNutrientSearchNotFound) {
		t.Fatalf("rolled-back purchase left a search: %v", err)
	}

	if _, err := f.pool.Exec(ctx, "ALTER TABLE product_nutrient_searches DROP CONSTRAINT reject_test_queue"); err != nil {
		t.Fatal(err)
	}
	if _, created, err := f.store.ReceiveStockLot(ctx, inventoryOwner, receive); err != nil || !created {
		t.Fatalf("retrying lot created=%t: %v", created, err)
	}
	original := requireSearch(t, f.store, inventoryOwner, product.ID, "queued")
	if _, created, err := f.store.CreateReceipt(ctx, inventoryOwner, receipt); err != nil || !created {
		t.Fatalf("retrying receipt created=%t: %v", created, err)
	}
	if same := requireSearch(t, f.store, inventoryOwner, product.ID, "queued"); !reflect.DeepEqual(same, original) {
		t.Fatalf("successful retry duplicated the confirmed lot search: %+v", same)
	}
}

func TestNutrientSearchConcurrentReceiptsAndWorkers(t *testing.T) {
	f := openInventoryFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	firstIdentity, secondIdentity := searchTestIdentity("Первый"), searchTestIdentity("Второй")
	first := createReadingTestProduct(t, f, inventoryOwner, firstIdentity)
	second := createReadingTestProduct(t, f, inventoryOwner, secondIdentity)
	past := time.Now().Add(-time.Hour)
	results := make(chan error, 2)
	for _, receipt := range []CreateReceipt{
		searchTestReceipt("1", past, firstIdentity, secondIdentity),
		searchTestReceipt("2", past, secondIdentity, firstIdentity),
	} {
		go func() {
			_, _, err := f.store.CreateReceipt(ctx, inventoryOwner, receipt)
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatalf("overlapping receipts failed to enqueue: %v", err)
		}
	}
	var jobs, receipts int
	err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM product_nutrient_searches),
		(SELECT count(*) FROM food_receipts)`).Scan(&jobs, &receipts)
	if err != nil || jobs != 2 || receipts != 2 {
		t.Fatalf("overlapping receipts produced receipts=%d jobs=%d: %v", receipts, jobs, err)
	}
	if _, err := f.store.PrioritizeNutrientSearch(ctx, inventoryOwner, first.ID); err != nil {
		t.Fatal(err)
	}
	// Simulate a worker that has claimed the highest priority row and not committed.
	err = pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM product_nutrient_searches
			WHERE account_id=$1 AND product_id=$2 FOR UPDATE`, inventoryOwner, first.ID); err != nil {
			return err
		}
		processed, err := f.store.ProcessNextNutrientSearch(ctx)
		if err != nil {
			return err
		}
		if !processed {
			t.Error("worker did not skip the locked priority row")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	requireSearch(t, f.store, inventoryOwner, first.ID, "queued")
	requireSearch(t, f.store, inventoryOwner, second.ID, "no_local_evidence")

	claimed := make(chan bool, 2)
	for range 2 {
		go func() {
			processed, err := f.store.ProcessNextNutrientSearch(ctx)
			results <- err
			claimed <- processed
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if a, b := <-claimed, <-claimed; a == b {
		t.Fatalf("remaining row processed twice or never: %t and %t", a, b)
	}
	requireSearch(t, f.store, inventoryOwner, first.ID, "no_local_evidence")
	requireSearchProcessed(t, f.store, false)
}
