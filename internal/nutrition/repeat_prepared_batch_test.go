package nutrition

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestFindPreparedBatchSourcesMatchesExactCaseFoldedName(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	if got, err := f.store.FindPreparedBatchSources(ctx, inventoryOwner, "Сырники"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no source should give an empty list: %+v, %v", got, err)
	}
	lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовое сырьё", "g", 100, time.Now().Add(-time.Hour)), time.Time{})
	foreignLot := f.receive("other-owner", f.receipt("other-owner", "Тестовое сырьё", "g", 100, time.Now().Add(-time.Hour)), time.Time{})
	var own []PreparedBatch
	for index := range 6 {
		own = append(own, repeatTestSource(t, f, inventoryOwner, "source-"+strconv.Itoa(index), "  СЫРНИКИ\t С ТВОРОГОМ  ",
			StockDebit{LotID: lot.ID, QuantityMilli: 1, QuantityUnit: "g"}))
	}
	repeatTestSource(t, f, inventoryOwner, "different-name", "Сырники с творогом и изюмом",
		StockDebit{LotID: lot.ID, QuantityMilli: 1, QuantityUnit: "g"})
	repeatTestSource(t, f, "other-owner", "foreign", "Сырники с творогом",
		StockDebit{LotID: foreignLot.ID, QuantityMilli: 1, QuantityUnit: "g"})

	found, err := f.store.FindPreparedBatchSources(ctx, inventoryOwner, "  сырники   с творогом ")
	if err != nil || len(found) != preparedBatchSourceLimit {
		t.Fatalf("exact normalized candidates = %+v, error=%v", found, err)
	}
	for index, source := range found {
		want := own[len(own)-1-index]
		if source.ID != want.ID || source.Name != want.Name || !source.PreparedAt.Equal(want.PreparedAt) {
			t.Fatalf("source %d = %+v, want %+v", index, source, want)
		}
	}
}

func TestResolvePreparedRecipeSourceUsesProvenIngredientsAcrossLots(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	const name = "Сырники с творогом"
	if got, found, err := f.store.ResolvePreparedRecipeSource(ctx, inventoryOwner, name, true); err != nil || found || got.ID != "" {
		t.Fatalf("empty history resolved a recipe: %+v, %t, %v", got, found, err)
	}
	curd, firstCurd := preparedProteinIngredient(t, f, "Творог тестовый", "g")
	flour, firstFlour := preparedProteinIngredient(t, f, "Мука тестовая", "g")
	secondCurd := repeatTestReceive(t, f, curd, 2000)
	repeatTestSource(t, f, inventoryOwner, "source-old", "СЫРНИКИ\t С ТВОРОГОМ", firstCurd, firstFlour,
		StockDebit{LotID: secondCurd.ID, QuantityMilli: 2000, QuantityUnit: "g"})
	newCurd := repeatTestReceive(t, f, curd, 3000)
	newFlour := repeatTestReceive(t, f, flour, 1000)
	latest, err := f.store.CreatePreparedBatch(ctx, inventoryOwner, "source-equivalent", CreatePreparedBatch{
		Name: name, YieldGrams: new(600), Ingredients: []StockDebit{
			{LotID: newFlour.ID, QuantityMilli: 1000, QuantityUnit: "g"},
			{LotID: newCurd.ID, QuantityMilli: 3000, QuantityUnit: "g"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	foreign := f.receive("other-owner", f.receipt("other-owner", "Творог тестовый", "g", 1000, time.Now().Add(-time.Hour)), time.Time{})
	repeatTestSource(t, f, "other-owner", "source-foreign", name, StockDebit{LotID: foreign.ID, QuantityMilli: 1000, QuantityUnit: "g"})
	got, found, err := f.store.ResolvePreparedRecipeSource(ctx, inventoryOwner, "  сырники   с творогом ", true)
	if err != nil || !found || got.ID != latest.ID || !got.PreparedAt.Equal(latest.PreparedAt) {
		t.Fatalf("equivalent recipes did not resolve: %+v, %t, %v", got, found, err)
	}
	if got, found, err = f.store.ResolvePreparedRecipeSource(ctx, "other-owner", name, true); err != nil || found || got.ID != "" {
		t.Fatalf("an unverified ingredient resolved a recipe: %+v, %t, %v", got, found, err)
	}
	differentCurd := repeatTestReceive(t, f, curd, 2000)
	differentFlour := repeatTestReceive(t, f, flour, 1000)
	repeatTestSource(t, f, inventoryOwner, "source-different", name,
		StockDebit{LotID: differentCurd.ID, QuantityMilli: 2000, QuantityUnit: "g"},
		StockDebit{LotID: differentFlour.ID, QuantityMilli: 1000, QuantityUnit: "g"})
	if got, found, err = f.store.ResolvePreparedRecipeSource(ctx, inventoryOwner, name, true); err != nil || found || got.ID != "" {
		t.Fatalf("different quantities resolved a recipe: %+v, %t, %v", got, found, err)
	}
}

func TestResolveFamiliarPreparedRecipeSourceRequiresThreeDistinctPreparations(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	const name = "Сырники"
	product, _ := preparedProteinIngredient(t, f, "Проверенный творог", "g")
	lot := repeatTestReceive(t, f, product, 5000)
	debit := StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "g"}
	assertSource := func(sameRecipe bool, wantID string) {
		t.Helper()
		got, found, err := f.store.ResolvePreparedRecipeSource(ctx, inventoryOwner, name, sameRecipe)
		if err != nil || found != (wantID != "") || got.ID != wantID {
			t.Fatalf("same_recipe=%t resolved %+v, %t, %v; want ID %q", sameRecipe, got, found, err, wantID)
		}
	}
	assertSource(false, "")
	first := repeatTestSource(t, f, inventoryOwner, "first", name, debit)
	assertSource(false, "")
	assertSource(true, first.ID)
	second := repeatTestSource(t, f, inventoryOwner, "second", name, debit)
	assertSource(false, "")
	assertSource(true, second.ID)
	if retried := repeatTestSource(t, f, inventoryOwner, "second", name, debit); retried.ID != second.ID {
		t.Fatal("duplicate confirmation created another preparation")
	}
	assertSource(false, "")
	third := repeatTestSource(t, f, inventoryOwner, "third", name, debit)
	assertSource(false, third.ID)
	assertSource(true, third.ID)
	different := debit
	different.QuantityMilli = 900
	repeatTestSource(t, f, inventoryOwner, "different", name, different)
	assertSource(false, "")
	assertSource(true, "")
}

func TestResolvePreparedRecipeSourceChecksHistoryOutsideDisplayLimit(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	const name = "Сырники"
	curd, _ := preparedProteinIngredient(t, f, "Проверенный творог", "g")
	lot := repeatTestReceive(t, f, curd, 10000)
	older := repeatTestSource(t, f, inventoryOwner, "older-source", name,
		StockDebit{LotID: lot.ID, QuantityMilli: 900, QuantityUnit: "g"})
	for index := range preparedBatchSourceLimit {
		repeatTestSource(t, f, inventoryOwner, "repeat-"+strconv.Itoa(index), name,
			StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "g"})
	}
	displayed, err := f.store.FindPreparedBatchSources(ctx, inventoryOwner, name)
	if err != nil || len(displayed) != preparedBatchSourceLimit {
		t.Fatalf("display list = %+v, error=%v", displayed, err)
	}
	for _, source := range displayed {
		if source.ID == older.ID {
			t.Fatal("older different recipe should be outside the display limit")
		}
	}
	for _, sameRecipe := range []bool{false, true} {
		if got, found, err := f.store.ResolvePreparedRecipeSource(ctx, inventoryOwner, name, sameRecipe); err != nil || found || got.ID != "" {
			t.Fatalf("bounded display list hid a different recipe (same_recipe=%t): %+v, %t, %v", sameRecipe, got, found, err)
		}
	}
}

func TestRepeatPreparedBatchRebindsExactProductAndReplaysWithoutWritingAMeal(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, old := preparedProteinIngredient(t, f, "Творог тестовый", "g")
	repeatTestComposition(t, f, product, true)
	old.QuantityMilli = 3000
	otherOld := repeatTestReceive(t, f, product, 3000)
	source := repeatTestSource(t, f, inventoryOwner, "old-source", "Сырники", old,
		StockDebit{LotID: otherOld.ID, QuantityMilli: 3000, QuantityUnit: "g"})
	recordTestPortion(t, f, source, "old-eaten-portion", testPortion("whole", 1, 4))

	variant, err := f.store.CreateProductCard(ctx, inventoryOwner, CreateProduct{Name: product.Name, Identity: &ProductIdentity{
		Variant: &ProductVariant{Brand: "Тестовая марка", Name: product.Name, PackageQuantityMilli: 9000, PackageUnit: "g"},
	}})
	if err != nil || variant.ID == product.ID {
		t.Fatalf("distinct package = %+v: %v", variant, err)
	}
	repeatTestComposition(t, f, variant, true)
	wrongLot := repeatTestReceive(t, f, variant, 9000)
	expired := repeatTestReceive(t, f, product, 6000)
	setTestLotExpiry(t, f.store, inventoryOwner, expired, "2000-01-01")
	live := repeatTestReceive(t, f, product, 6000)
	setTestLotExpiry(t, f.store, inventoryOwner, live, f.store.inventoryDay(time.Now()))

	preview, err := f.store.PreviewPreparedBatchRepeat(ctx, inventoryOwner, source.ID)
	want := []PreparedBatchRepeatIngredient{{
		ProductID: product.ID, Name: product.Name, QuantityMilli: 6000, QuantityUnit: "g", Status: "matched",
		LotID: live.ID, ExpiryStatus: "today",
	}}
	if err != nil || preview.Source.ID != source.ID || !reflect.DeepEqual(preview.Ingredients, want) {
		t.Fatalf("preview = %+v, want %+v, error=%v", preview, want, err)
	}
	if _, err := f.store.PreviewPreparedBatchRepeat(ctx, "other-owner", source.ID); !errors.Is(err, ErrPreparedBatchNotFound) {
		t.Fatalf("foreign preview error = %v", err)
	}
	before, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil {
		t.Fatal(err)
	}
	debits := repeatTestDebits(t, preview)
	result, err := f.store.RepeatPreparedBatch(ctx, inventoryOwner, "new-cooking", source.ID, RepeatPreparedBatch{Ingredients: debits})
	if err != nil || result.ID == source.ID || result.Name != source.Name || result.YieldGrams != nil ||
		!reflect.DeepEqual(result.Ingredients, debits) {
		t.Fatalf("new batch = %+v, error=%v", result, err)
	}
	replayed, err := f.store.RepeatPreparedBatch(ctx, inventoryOwner, "new-cooking", strings.ToUpper(source.ID),
		RepeatPreparedBatch{Ingredients: []StockDebit{{LotID: strings.ToUpper(live.ID), QuantityMilli: 6000, QuantityUnit: "g"}}})
	if err != nil || !reflect.DeepEqual(replayed, result) {
		t.Fatalf("repeat with a consumed lot = %+v, original=%+v, error=%v", replayed, result, err)
	}
	if _, err := f.store.RepeatPreparedBatch(ctx, inventoryOwner, "new-cooking", source.ID,
		RepeatPreparedBatch{YieldGrams: new(200), Ingredients: debits}); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("changed retry error = %v", err)
	}
	after, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("cooking changed diary state before=%+v after=%+v err=%v", before, after, err)
	}
	expectPreparedRemainder(t, f, source, 3, 4)
	for id, expected := range map[string]int64{live.ID: 0, wrongLot.ID: 9000, expired.ID: 6000} {
		lot, err := f.store.StockLot(ctx, inventoryOwner, id)
		if err != nil || lot.RemainingQuantityMilli != expected {
			t.Fatalf("lot %s balance=%d want=%d err=%v", id, lot.RemainingQuantityMilli, expected, err)
		}
	}
}

func TestRepeatPreparedBatchRejectsNewStockCountAndAmbiguousOrUnknownPlan(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	first, firstOld := preparedProteinIngredient(t, f, "Творог 1", "g")
	second, secondOld := preparedProteinIngredient(t, f, "Творог 2", "g")
	firstOld.QuantityMilli, secondOld.QuantityMilli = 3000, 3000
	repeatTestComposition(t, f, first, true)
	repeatTestComposition(t, f, second, false)
	source := repeatTestSource(t, f, inventoryOwner, "old-two", "Сырники с творогом", firstOld, secondOld)
	liveFirst := repeatTestReceive(t, f, first, 3000)
	liveSecond := repeatTestReceive(t, f, second, 3000)
	preview, err := f.store.PreviewPreparedBatchRepeat(ctx, inventoryOwner, source.ID)
	if err != nil || len(preview.Ingredients) != 2 || preview.Ingredients[0].Status != "matched" ||
		preview.Ingredients[1].Status != "composition_unknown" || preview.Ingredients[1].LotID != "" {
		t.Fatalf("incomplete composition preview = %+v, error=%v", preview, err)
	}
	repeatTestComposition(t, f, second, true)
	ambiguous := repeatTestReceive(t, f, second, 3000)
	preview, err = f.store.PreviewPreparedBatchRepeat(ctx, inventoryOwner, source.ID)
	if err != nil || preview.Ingredients[1].Status != "ambiguous" || preview.Ingredients[1].LotID != "" {
		t.Fatalf("two stock lots preview = %+v, error=%v", preview, err)
	}
	setTestLotExpiry(t, f.store, inventoryOwner, ambiguous, "2000-01-01")
	preview, err = f.store.PreviewPreparedBatchRepeat(ctx, inventoryOwner, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	debits := repeatTestDebits(t, preview)
	if _, created, err := f.store.CreateStockCount(ctx, inventoryOwner, CreateStockCount{
		Name: second.Name, QuantityMilli: new(int64(0)), QuantityUnit: "g", CountedAt: time.Now().Add(-time.Microsecond),
	}); err != nil || !created {
		t.Fatalf("count created=%v error=%v", created, err)
	}
	if _, err := f.store.RepeatPreparedBatch(ctx, inventoryOwner, "blocked-by-count", source.ID,
		RepeatPreparedBatch{Ingredients: debits}); !errors.Is(err, ErrPreparedBatchPlanChanged) {
		t.Fatalf("stale plan error=%v", err)
	}
	for _, before := range []StockLot{liveFirst, liveSecond} {
		lot, err := f.store.StockLot(ctx, inventoryOwner, before.ID)
		if err != nil || lot.RemainingQuantityMilli != before.RemainingQuantityMilli {
			t.Fatalf("failed repeat spent lot %s: %+v error=%v", before.ID, lot, err)
		}
	}
}

func TestRepeatPreparedBatchTreatsSmallerActiveLotAsAmbiguous(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	product, old := preparedProteinIngredient(t, f, "Творог тестовый", "g")
	repeatTestComposition(t, f, product, true)
	old.QuantityMilli = 3000
	otherOld := repeatTestReceive(t, f, product, 397000)
	source := repeatTestSource(t, f, inventoryOwner, "source-400g", "Сырники", old,
		StockDebit{LotID: otherOld.ID, QuantityMilli: 397000, QuantityUnit: "g"})
	large := repeatTestReceive(t, f, product, 500000)
	preview, err := f.store.PreviewPreparedBatchRepeat(ctx, inventoryOwner, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	confirmed := repeatTestDebits(t, preview)
	if len(confirmed) != 1 || confirmed[0].LotID != large.ID || confirmed[0].QuantityMilli != 400000 {
		t.Fatalf("single eligible lot preview = %+v", preview)
	}

	small := repeatTestReceive(t, f, product, 100000)
	expectStatus := func(status string) {
		t.Helper()
		got, err := f.store.PreviewPreparedBatchRepeat(ctx, inventoryOwner, source.ID)
		if err != nil || len(got.Ingredients) != 1 || got.Ingredients[0].Status != status || got.Ingredients[0].LotID != "" {
			t.Fatalf("want %s without a selected lot: %+v, %v", status, got, err)
		}
	}
	expectStatus("ambiguous")
	if _, err := f.store.RepeatPreparedBatch(ctx, inventoryOwner, "blocked-by-smaller-lot", source.ID,
		RepeatPreparedBatch{Ingredients: confirmed}); !errors.Is(err, ErrPreparedBatchPlanChanged) {
		t.Fatalf("two eligible lots accepted the previous plan: %v", err)
	}
	for _, before := range []StockLot{large, small} {
		lot, err := f.store.StockLot(ctx, inventoryOwner, before.ID)
		if err != nil || lot.RemainingQuantityMilli != before.RemainingQuantityMilli {
			t.Fatalf("failed repeat spent lot %s: %+v error=%v", before.ID, lot, err)
		}
	}
	setTestLotExpiry(t, f.store, inventoryOwner, large, "2000-01-01")
	expectStatus("stock_unavailable")
}

func TestRepeatPreparedBatchWaitsForExpiryAndRejectsChangedLot(t *testing.T) {
	f := openInventoryFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	product, old := preparedProteinIngredient(t, f, "Творог тестовый", "g")
	old.QuantityMilli = 3000
	repeatTestComposition(t, f, product, true)
	source := repeatTestSource(t, f, inventoryOwner, "old-source", "Сырники", old)
	live := repeatTestReceive(t, f, product, 3000)
	preview, err := f.store.PreviewPreparedBatchRepeat(ctx, inventoryOwner, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	debits := repeatTestDebits(t, preview)

	config := f.pool.Config()
	application := config.ConnConfig.RuntimeParams["search_path"] + "_repeat"
	config.ConnConfig.RuntimeParams["application_name"] = application
	concurrentPool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer concurrentPool.Close()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `UPDATE inventory_lots SET expires_on='2000-01-01'
		WHERE account_id=$1 AND id=$2`, inventoryOwner, live.ID); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := NewStore(concurrentPool).RepeatPreparedBatch(ctx, inventoryOwner, "concurrent-expiry", source.ID,
			RepeatPreparedBatch{Ingredients: debits})
		result <- err
	}()
	waitForBlockedQuery(t, ctx, f.pool, application, "SELECT id FROM inventory_lots")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, ErrPreparedBatchPlanChanged) {
		t.Fatalf("changed expiry repeated batch: %v", err)
	}
	after, err := f.store.StockLot(ctx, inventoryOwner, live.ID)
	if err != nil || after.RemainingQuantityMilli != live.RemainingQuantityMilli {
		t.Fatalf("failed repeat spent the expired lot: %+v, %v", after, err)
	}
}

func repeatTestSource(t *testing.T, f *inventoryFixture, account, operation, name string, debits ...StockDebit) PreparedBatch {
	t.Helper()
	batch, err := f.store.CreatePreparedBatch(t.Context(), account, operation, CreatePreparedBatch{
		Name: name, YieldGrams: new(500), Ingredients: debits,
	})
	if err != nil {
		t.Fatal(err)
	}
	return batch
}

func repeatTestReceive(t *testing.T, f *inventoryFixture, product Product, quantity int64) StockLot {
	t.Helper()
	f.receipts++
	receipt, _, err := f.store.CreateReceipt(t.Context(), inventoryOwner, CreateReceipt{
		FiscalIdentity: FiscalReceiptIdentity{FN: "1", FD: strconv.Itoa(f.receipts), FP: "3"},
		PurchasedAt:    time.Now().Add(-time.Hour),
		Items: []ReceiptItem{{
			Name: product.Name, Identity: product.Identity, QuantityMilli: quantity, QuantityUnit: "g",
		}},
	})
	if err != nil || len(receipt.Items) != 1 || receipt.Items[0].ProductID == nil || *receipt.Items[0].ProductID != product.ID {
		t.Fatalf("test lot did not link exact product %s: %+v, %v", product.ID, receipt, err)
	}
	return f.receive(inventoryOwner, receipt, time.Time{})
}

func repeatTestComposition(t *testing.T, f *inventoryFixture, product Product, complete bool) {
	t.Helper()
	nutrients := []ProductNutrientInput{
		{NutrientCode: "energy", AmountMilli: new(int64(90000)), Unit: "kcal", BasisMilli: 100000, BasisUnit: "g"},
		{NutrientCode: "protein", AmountMilli: new(int64(10000)), Unit: "g", BasisMilli: 100000, BasisUnit: "g"},
		{NutrientCode: "fat", AmountMilli: new(int64(0)), Unit: "g", BasisMilli: 100000, BasisUnit: "g"},
	}
	if complete {
		nutrients = append(nutrients, ProductNutrientInput{
			NutrientCode: "carbohydrate", AmountMilli: new(int64(3000)), Unit: "g", BasisMilli: 100000, BasisUnit: "g",
		})
	}
	if _, err := f.store.RecordProductComposition(t.Context(), inventoryOwner, product.ID, ProductCompositionInput{
		SourceURL: "https://example.test/label", Nutrients: nutrients,
	}); err != nil {
		t.Fatal(err)
	}
}

func repeatTestDebits(t *testing.T, preview PreparedBatchRepeatPreview) []StockDebit {
	t.Helper()
	result := make([]StockDebit, 0, len(preview.Ingredients))
	for _, ingredient := range preview.Ingredients {
		if ingredient.Status != "matched" || ingredient.LotID == "" {
			t.Fatalf("test plan not matched: %+v", preview)
		}
		result = append(result, StockDebit{LotID: ingredient.LotID, QuantityMilli: ingredient.QuantityMilli, QuantityUnit: ingredient.QuantityUnit})
	}
	return result
}
