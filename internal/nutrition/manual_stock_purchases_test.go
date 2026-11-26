package nutrition

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func manualPurchaseProduct() CreateProduct {
	identity := testPackageIdentity()
	return CreateProduct{Name: "Тестовое какао", Identity: &identity}
}

func manualPurchaseInput(product *CreateProduct, at time.Time) CreateManualStockLot {
	return CreateManualStockLot{Product: product, PurchasedAt: at, QuantityMilli: 1000, QuantityUnit: "piece"}
}

func requireManualPurchase(t *testing.T, f *inventoryFixture, operation string, input CreateManualStockLot) StockLot {
	t.Helper()
	lot, created, err := f.store.ReceiveManualStockLot(t.Context(), inventoryOwner, operation, input)
	if err != nil || !created || lot.ID == "" || lot.ManualPurchase == nil || lot.ManualPurchase.ProductID == "" {
		t.Fatalf("manual purchase = %+v created=%t: %v", lot, created, err)
	}
	return lot
}

func TestManualStockPurchaseKeepsQueueAndReturnsRemainderOnReplay(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	productInput := manualPurchaseProduct()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	input := manualPurchaseInput(&productInput, at.Add(100*time.Nanosecond))
	input.QuantityMilli = 2000
	first := requireManualPurchase(t, f, "buy", input)
	if first.ReceiptID != "" || first.ItemPosition != 0 || first.QuantityUnit != "piece" || first.ReceivedQuantityMilli != 2000 ||
		first.ManualPurchase.Name != productInput.Name || first.ManualPurchase.PurchasedAt != at || first.ReceivedAt.Before(at) {
		t.Fatalf("invalid saved source: %+v %+v", first, first.ManualPurchase)
	}
	encoded, err := json.Marshal(first)
	if err != nil || strings.Contains(string(encoded), `"receipt_id"`) || strings.Contains(string(encoded), `"item_position"`) ||
		!strings.Contains(string(encoded), `"manual_purchase"`) {
		t.Fatalf("manual lot has receipt metadata: %s: %v", encoded, err)
	}
	if saved, err := f.store.StockLot(ctx, inventoryOwner, first.ID); err != nil || !reflect.DeepEqual(saved, first) {
		t.Fatalf("manual lot GET = %+v: %v", saved, err)
	}
	if _, err := f.store.StockLot(ctx, "other-owner", first.ID); !errors.Is(err, ErrStockLotNotFound) {
		t.Fatalf("manual lot readable by another account: %v", err)
	}
	productID := first.ManualPurchase.ProductID
	initial := requireSearch(t, f.store, inventoryOwner, productID, "queued")
	f.spend(first, "open-pack", 1000)

	normalized := manualPurchaseProduct()
	normalized.Name = " " + normalized.Name + " "
	normalized.Identity.GTIN = "0" + normalized.Identity.GTIN
	normalized.Identity.Variant.Brand = strings.ToUpper(normalized.Identity.Variant.Brand)
	normalized.Identity.Variant.Name = strings.ToLower(normalized.Identity.Variant.Name)
	retry := manualPurchaseInput(&normalized, at.Add(500*time.Nanosecond).In(time.FixedZone("test-offset", 3*3600)))
	retry.QuantityMilli = input.QuantityMilli
	replayed, created, err := f.store.ReceiveManualStockLot(ctx, inventoryOwner, "buy", retry)
	first.RemainingQuantityMilli = 1000
	if err != nil || created || !reflect.DeepEqual(replayed, first) {
		t.Fatalf("replayed current stock = %+v created=%t: %v", replayed, created, err)
	}
	retry.QuantityMilli++
	if _, _, err := f.store.ReceiveManualStockLot(ctx, inventoryOwner, "buy", retry); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("changed request reusing the key = %v", err)
	}

	second := requireManualPurchase(t, f, "buy-another", CreateManualStockLot{
		ProductID: strings.ToUpper(productID), PurchasedAt: at.Add(time.Minute), QuantityMilli: 1000, QuantityUnit: "piece",
	})
	if second.ID == first.ID || second.ManualPurchase.ProductID != productID {
		t.Fatalf("other purchase did not add a separate lot: %+v", second)
	}
	if same := requireSearch(t, f.store, inventoryOwner, productID, "queued"); !reflect.DeepEqual(same, initial) {
		t.Fatalf("repeat purchase created or changed the shared search: %+v", same)
	}
	f.expectInventory(productInput.Name, "piece", "calculated", 2000, 2000, nil)

	product, err := f.store.Product(ctx, inventoryOwner, productID)
	if err != nil {
		t.Fatal(err)
	}
	version := prepareProteinComposition(t, f, product, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(10000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	requireSearchProcessed(t, f.store, true)
	found := requireSearch(t, f.store, inventoryOwner, productID, "found")
	if found.ID != initial.ID || found.CompositionVersionID == nil || *found.CompositionVersionID != version.ID {
		t.Fatalf("worker did not process the shared manual job: %+v", found)
	}
	var receipts, meals int
	err = f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM food_receipts), (SELECT count(*) FROM meals)`).Scan(&receipts, &meals)
	if err != nil || receipts != 0 || meals != 0 {
		t.Fatalf("manual purchase fabricated receipts=%d or meals=%d: %v", receipts, meals, err)
	}
}

func TestManualStockPurchaseRejectsUnresolvedIdentityAndInvalidInput(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	at := time.Now().Add(-time.Hour)
	exactInput := manualPurchaseProduct()
	exact := createReadingTestProduct(t, f, inventoryOwner, exactInput.Identity)
	duplicate := createReadingTestProduct(t, f, inventoryOwner, &ProductIdentity{Variant: exactInput.Identity.Variant})
	foreign := createReadingTestProduct(t, f, "other-owner", exactInput.Identity)
	nameOnly := createReadingTestProduct(t, f, inventoryOwner, nil)
	variantOnlyIdentity := searchTestIdentity("Отдельный вариант")
	variantOnly := createReadingTestProduct(t, f, inventoryOwner, variantOnlyIdentity)

	wrongVariant, unknownGTIN, ambiguous := manualPurchaseProduct(), manualPurchaseProduct(), manualPurchaseProduct()
	wrongVariant.Identity.Variant.PackageQuantityMilli++
	unknownGTIN.Identity.GTIN = "5901234123457"
	ambiguous.Identity.GTIN = ""
	competingGTIN := CreateProduct{Name: "Отдельный вариант", Identity: &ProductIdentity{GTIN: "5901234123457", Variant: variantOnlyIdentity.Variant}}
	tooLarge := manualPurchaseProduct()
	tooLarge.Identity.Variant.PackageQuantityMilli = maxManualQuantityMilli + 1
	for _, test := range []struct {
		name  string
		input CreateManualStockLot
		want  error
	}{
		{"both sources", CreateManualStockLot{ProductID: exact.ID, Product: &exactInput}, InvalidStockInput{Field: "product"}},
		{"no source", CreateManualStockLot{}, InvalidStockInput{Field: "product"}},
		{"no time", manualPurchaseInput(&exactInput, time.Time{}), InvalidStockInput{Field: "purchased_at"}},
		{"future", manualPurchaseInput(&exactInput, time.Now().Add(time.Hour)), ErrManualPurchaseInFuture},
		{"zero quantity", CreateManualStockLot{ProductID: exact.ID, PurchasedAt: at, QuantityUnit: "piece"}, InvalidStockInput{Field: "quantity_milli"}},
		{"unsafe amount", CreateManualStockLot{ProductID: exact.ID, PurchasedAt: at, QuantityMilli: maxManualQuantityMilli + 1, QuantityUnit: "piece"},
			InvalidStockInput{Field: "quantity_milli"}},
		{"unsupported unit", CreateManualStockLot{ProductID: exact.ID, PurchasedAt: at, QuantityMilli: 1000, QuantityUnit: "kg"},
			InvalidStockInput{Field: "quantity_unit"}},
		{"bad UUID", CreateManualStockLot{ProductID: "bad", PurchasedAt: at, QuantityMilli: 1000, QuantityUnit: "piece"},
			InvalidStockInput{Field: "product_id"}},
		{"foreign UUID", CreateManualStockLot{ProductID: foreign.ID, PurchasedAt: at, QuantityMilli: 1000, QuantityUnit: "piece"}, ErrProductNotFound},
		{"conflicting matched barcode", manualPurchaseInput(&wrongVariant, at), ErrManualProductUnresolved},
		{"unknown barcode with multiple variants", manualPurchaseInput(&unknownGTIN, at), ErrManualProductUnresolved},
		{"unknown barcode with unique variant", manualPurchaseInput(&competingGTIN, at), ErrManualProductUnresolved},
		{"ambiguous variant", manualPurchaseInput(&ambiguous, at), ErrManualProductUnresolved},
		{"name but no identity", manualPurchaseInput(&CreateProduct{Name: "Только название"}, at), ErrManualProductUnresolved},
		{"unknown barcode without variant", manualPurchaseInput(&CreateProduct{Name: "Только штрихкод", Identity: &ProductIdentity{GTIN: "5901234123457"}}, at), ErrManualProductUnresolved},
		{"unsafe package amount", manualPurchaseInput(&tooLarge, at), InvalidStockInput{Field: "product"}},
	} {
		if lot, created, err := f.store.ReceiveManualStockLot(ctx, inventoryOwner, "try", test.input); lot.ID != "" || created || !errors.Is(err, test.want) {
			t.Fatalf("%s = %+v created=%t: got %v want %v", test.name, lot, created, err, test.want)
		}
	}
	var lots, jobs int
	err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM inventory_lots),
		(SELECT count(*) FROM product_nutrient_searches)`).Scan(&lots, &jobs)
	if err != nil || lots != 0 || jobs != 0 {
		t.Fatalf("invalid commands created lots=%d jobs=%d: %v", lots, jobs, err)
	}

	known := requireManualPurchase(t, f, "try", manualPurchaseInput(&exactInput, at))
	if known.ManualPurchase.ProductID != exact.ID {
		t.Fatalf("unique GTIN did not take precedence over variant candidates: %+v", known)
	}
	selected := requireManualPurchase(t, f, "explicit-variant", CreateManualStockLot{
		ProductID: duplicate.ID, PurchasedAt: at, QuantityMilli: 1000, QuantityUnit: "piece",
	})
	if selected.ManualPurchase.ProductID != duplicate.ID {
		t.Fatalf("explicit variant selection was ignored: %+v", selected)
	}
	byVariant := requireManualPurchase(t, f, "unique-variant", manualPurchaseInput(&CreateProduct{Name: "Тестовый вариант", Identity: variantOnlyIdentity}, at))
	if byVariant.ManualPurchase.ProductID != variantOnly.ID {
		t.Fatalf("unique variant was not resolved: %+v", byVariant)
	}
	legacy := requireManualPurchase(t, f, "explicit-name-only", CreateManualStockLot{
		ProductID: nameOnly.ID, PurchasedAt: at, QuantityMilli: 1000, QuantityUnit: "piece",
	})
	if legacy.ManualPurchase.ProductID != nameOnly.ID || legacy.ManualPurchase.Name != nameOnly.Name {
		t.Fatalf("explicit legacy identity was not used: %+v", legacy)
	}
	requireSearch(t, f.store, inventoryOwner, nameOnly.ID, "queued")
}

func TestManualStockPurchaseRollsBackAndSerializesCompetingIntents(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product := manualPurchaseProduct()
	input := manualPurchaseInput(&product, time.Now().Add(-time.Hour))
	before := snapshotRecoveryRehearsal(t, f.pool)
	if _, err := f.pool.Exec(ctx, "ALTER TABLE product_nutrient_searches ADD CONSTRAINT reject_test_queue CHECK (false)"); err != nil {
		t.Fatal(err)
	}
	if lot, created, err := f.store.ReceiveManualStockLot(ctx, inventoryOwner, "one", input); err == nil || created || lot.ID != "" {
		t.Fatalf("failed enqueue left a manual purchase: %+v created=%t: %v", lot, created, err)
	}
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, f.pool))
	if _, err := f.pool.Exec(ctx, "ALTER TABLE product_nutrient_searches DROP CONSTRAINT reject_test_queue"); err != nil {
		t.Fatal(err)
	}
	type result struct {
		lot     StockLot
		created bool
		err     error
	}
	results := make(chan result, 3)
	for _, operation := range []string{"one", "two", "one"} {
		go func(key string) {
			lot, created, err := f.store.ReceiveManualStockLot(ctx, inventoryOwner, key, input)
			results <- result{lot, created, err}
		}(operation)
	}
	productIDs, lotIDs, createdCount := make(map[string]bool), make(map[string]bool), 0
	for range 3 {
		got := <-results
		if got.err != nil || got.lot.ManualPurchase == nil {
			t.Fatalf("concurrent purchases = %+v", got)
		}
		lotIDs[got.lot.ID] = true
		productIDs[got.lot.ManualPurchase.ProductID] = true
		if got.created {
			createdCount++
		}
	}
	var products, jobs, lots int
	err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM food_products),
		(SELECT count(*) FROM product_nutrient_searches), (SELECT count(*) FROM inventory_lots)`).Scan(&products, &jobs, &lots)
	if err != nil || products != 1 || jobs != 1 || lots != 2 || len(productIDs) != 1 || len(lotIDs) != 2 || createdCount != 2 {
		t.Fatalf("concurrent counts products=%d/%d jobs=%d lots=%d/%d created=%d: %v",
			products, len(productIDs), jobs, lots, len(lotIDs), createdCount, err)
	}
}

func TestManualStockPurchaseKeepsInventoryChronologyAndPreparedProtein(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	productInput := manualPurchaseProduct()
	countedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	count, created, err := f.store.CreateStockCount(ctx, inventoryOwner, CreateStockCount{
		Name: productInput.Name, QuantityMilli: new(int64(1000)), QuantityUnit: "g", CountedAt: countedAt,
	})
	if err != nil || !created {
		t.Fatalf("stock count created=%t: %v", created, err)
	}
	lot := requireManualPurchase(t, f, "ingredient", CreateManualStockLot{
		Product: &productInput, PurchasedAt: countedAt.Add(time.Minute), QuantityMilli: 3000, QuantityUnit: "g",
	})
	f.expectInventory(productInput.Name, "g", "calculated", 4000, 4000, &count)
	product, err := f.store.Product(ctx, inventoryOwner, lot.ManualPurchase.ProductID)
	if err != nil {
		t.Fatal(err)
	}
	prepareProteinComposition(t, f, product, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(10000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	known := StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "g"}
	batch := preparedTestBatch(t, f, "prepare-known", nil, known)
	f.expectInventory(productInput.Name, "g", "calculated", 3000, 3000, &count)
	meal := recordTestPortion(t, f, batch, "eat-known", testPortion("whole", 1, 1))
	if meal.ProteinMg == nil || *meal.ProteinMg != 100 {
		t.Fatalf("manual lot protein was not used: %+v", meal)
	}

	legacy := createReadingTestProduct(t, f, inventoryOwner, nil)
	unknown := requireManualPurchase(t, f, "unknown-ingredient", CreateManualStockLot{
		ProductID: legacy.ID, PurchasedAt: countedAt.Add(-time.Minute), QuantityMilli: 2000, QuantityUnit: "g",
	})
	batch = preparedTestBatch(t, f, "prepare-mixed", nil, known, StockDebit{LotID: unknown.ID, QuantityMilli: 1000, QuantityUnit: "g"})
	meal = recordTestPortion(t, f, batch, "eat-mixed", testPortion("whole", 1, 1))
	if meal.ProteinMg != nil {
		t.Fatalf("missing ingredient composition was dropped from the calculation: %+v", meal)
	}
	expectPreparedLotBalance(t, f.store, lot, 1000)
	expectPreparedLotBalance(t, f.store, unknown, 1000)
}
