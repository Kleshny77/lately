package nutrition

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Order matters because the copy keeps the same foreign keys and IDs.
var recoveryRehearsalTables = []string{
	"accounts",
	"food_products",
	"food_product_composition_versions",
	"food_product_nutrients",
	"food_receipts",
	"food_receipt_items",
	"inventory_lots",
	"inventory_counts",
	"meals",
	"meal_revisions",
	"meal_operations",
	"meal_changes",
	"meal_pending_stock_debits",
	"meal_stock_debits",
	"inventory_lot_adjustments",
}

const rehearsalMealPortion = "prepared_meal_portion"

var (
	errRecoveryEvidence   = errors.New("review: exact physical expense evidence is missing")
	errRecoveryChronology = errors.New("review: expense predates the lot receipt or is in the future")
	errRecoveryConflict   = errors.New("review: meal already links to a different or restored debit")
	errRecoveryCategory   = errors.New("separate operation")
)

type recoveryCandidate struct {
	category     string
	account      string
	mealID       string
	debit        StockDebit
	confirmed    bool
	physicalTime time.Time
}

func applyRecoveryCandidate(ctx context.Context, destination *Store, candidate recoveryCandidate) (bool, error) {
	if candidate.category != rehearsalMealPortion {
		return false, errRecoveryCategory
	}
	if !candidate.confirmed || candidate.physicalTime.IsZero() || candidate.debit.LotID == "" {
		return false, errRecoveryEvidence
	}
	if candidate.physicalTime.After(time.Now()) {
		return false, errRecoveryChronology
	}
	if err := candidate.debit.validate(""); err != nil {
		return false, err
	}
	physicalTime := candidate.physicalTime.UTC().Truncate(time.Microsecond)
	applied := false
	err := pgx.BeginTxFunc(ctx, destination.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, candidate.account); err != nil {
			return err
		}
		var activeMeal string
		err := tx.QueryRow(ctx, `SELECT id::text FROM meals WHERE account_id=$1 AND id=$2 AND deleted_at IS NULL`,
			candidate.account, candidate.mealID).Scan(&activeMeal)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		lot, err := readStockLot(tx.QueryRow(ctx, `SELECT `+stockLotColumns+` FROM inventory_lots WHERE account_id=$1 AND id=$2`,
			candidate.account, candidate.debit.LotID))
		if err != nil {
			return err
		}
		if physicalTime.Before(lot.ReceivedAt) {
			return errRecoveryChronology
		}
		if lot.QuantityUnit != candidate.debit.QuantityUnit {
			return ErrStockUnitMismatch
		}

		var previousLot string
		var previousAmount int64
		var previousTime time.Time
		var restoredAt *time.Time
		err = tx.QueryRow(ctx, `SELECT lot_id::text, quantity_milli, debited_at, restored_at FROM meal_stock_debits
			WHERE account_id=$1 AND meal_id=$2`, candidate.account, candidate.mealID).
			Scan(&previousLot, &previousAmount, &previousTime, &restoredAt)
		if err == nil {
			if restoredAt != nil || previousLot != lot.ID || previousAmount != candidate.debit.QuantityMilli || !previousTime.Equal(physicalTime) {
				return errRecoveryConflict
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		if _, err := debitStockLot(ctx, tx, candidate.account, candidate.debit); err != nil {
			return err
		}
		// Insert the confirmed physical time with the debit. A timestamp from the rehearsal
		// would put a historical expense on the wrong side of a later count.
		_, err = tx.Exec(ctx, `INSERT INTO meal_stock_debits (account_id,meal_id,lot_id,quantity_milli,debited_at)
			VALUES ($1,$2,$3,$4,$5)`, candidate.account, candidate.mealID, lot.ID, candidate.debit.QuantityMilli, physicalTime)
		applied = err == nil
		return err
	})
	return applied && err == nil, err
}

func cloneRecoveryRehearsalRows(t *testing.T, source, destination *pgxpool.Pool) {
	t.Helper()
	sourceSchema := source.Config().ConnConfig.RuntimeParams["search_path"]
	copySchema := destination.Config().ConnConfig.RuntimeParams["search_path"]
	if sourceSchema == "" || copySchema == "" || sourceSchema == copySchema {
		t.Fatal("rehearsal requires separate test schemas")
	}
	err := pgx.BeginTxFunc(t.Context(), destination, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		for _, table := range recoveryRehearsalTables {
			origin := pgx.Identifier{sourceSchema, table}.Sanitize()
			target := pgx.Identifier{copySchema, table}.Sanitize()
			if _, err := tx.Exec(t.Context(), `INSERT INTO `+target+` SELECT * FROM `+origin); err != nil {
				return fmt.Errorf("copy %s: %w", table, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func snapshotRecoveryRehearsal(t *testing.T, pool *pgxpool.Pool) map[string]string {
	t.Helper()
	snapshot := make(map[string]string, len(recoveryRehearsalTables))
	err := pgx.BeginTxFunc(t.Context(), pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		for _, table := range recoveryRehearsalTables {
			var rows string
			err := tx.QueryRow(t.Context(), `SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY to_jsonb(r)), '[]')::text FROM `+
				pgx.Identifier{table}.Sanitize()+` AS r`).Scan(&rows)
			if err != nil {
				return fmt.Errorf("snapshot %s: %w", table, err)
			}
			snapshot[table] = rows
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func expectRecoverySnapshot(t *testing.T, before, after map[string]string, changed ...string) {
	t.Helper()
	for _, table := range recoveryRehearsalTables {
		same := before[table] == after[table]
		wantSame := !slices.Contains(changed, table)
		if same != wantSame {
			t.Fatalf("%s has unexpected equality %t:\nbefore %s\nafter  %s", table, same, before[table], after[table])
		}
	}
}

func TestInventoryRecoveryRehearsal(t *testing.T) {
	ctx := t.Context()
	source := openInventoryFixture(t)
	copyPool := openNutritionTestPool(t, ctx)
	copyStore := NewStore(copyPool)
	if err := copyStore.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	copied := &inventoryFixture{t: t, pool: copyPool, store: copyStore}

	const name = "Тестовое готовое блюдо"
	receivedAt := time.Date(2025, 2, 2, 12, 0, 0, 0, time.UTC)
	spentAt := receivedAt.Add(time.Hour)
	countedAt := spentAt.Add(time.Hour)
	receipt := source.receipt(inventoryOwner, name, "g", 500_000, receivedAt.Add(-time.Hour))
	lot := source.receive(inventoryOwner, receipt, receivedAt)
	otherLot := source.receive(inventoryOwner, source.receipt(inventoryOwner, "Другая партия", "g", 600_000, receipt.PurchasedAt), receivedAt)
	foreign := source.receive("other-owner", source.receipt("other-owner", name, "g", 500_000, receipt.PurchasedAt), receivedAt)

	product, err := source.store.CreateProduct(ctx, inventoryOwner, name)
	if err != nil {
		t.Fatal(err)
	}
	composition, err := source.store.RecordProductComposition(ctx, inventoryOwner, product.ID, ProductCompositionInput{
		SourceURL: "https://example.test/prepared-meal-label",
		Nutrients: []ProductNutrientInput{
			{NutrientCode: "energy", AmountMilli: new(int64(150_000)), Unit: "kcal", BasisMilli: 100_000, BasisUnit: "g"},
			{NutrientCode: "protein", AmountMilli: new(int64(10_000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
			{NutrientCode: "fat", AmountMilli: new(int64(3_000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
			{NutrientCode: "carbohydrate", AmountMilli: new(int64(20_000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
		},
	})
	if err != nil || len(composition.Nutrients) != 4 {
		t.Fatalf("seed composition: %+v: %v", composition, err)
	}
	input := CreateMeal{Name: name, Date: "2025-02-02", Grams: 121, CompositionVersionID: &composition.ID}
	meal, err := source.store.Create(ctx, inventoryOwner, "log-prepared-meal", input)
	if err != nil || meal.ProteinMg == nil || *meal.ProteinMg != 12_100 {
		t.Fatalf("seed food diary: %+v: %v", meal, err)
	}
	reviewMeal, err := source.store.Create(ctx, inventoryOwner, "log-for-review", CreateMeal{Name: "Покупное готовое блюдо", Date: input.Date, Grams: 200})
	if err != nil {
		t.Fatal(err)
	}
	deleted := source.consume(lot, "log-then-remove", 1000)
	if err := source.store.Delete(ctx, inventoryOwner, "remove-meal", deleted.ID, deleted.Revision); err != nil {
		t.Fatal(err)
	}

	count, created, err := source.store.CreateStockCount(ctx, inventoryOwner, CreateStockCount{
		Name: name, QuantityMilli: new(int64(379_000)), QuantityUnit: "g", CountedAt: countedAt,
	})
	if err != nil || !created {
		t.Fatalf("seed count: %+v created=%t: %v", count, created, err)
	}

	sourceSnapshot := snapshotRecoveryRehearsal(t, source.pool)
	cloneRecoveryRehearsalRows(t, source.pool, copyPool)
	before := snapshotRecoveryRehearsal(t, copyPool)
	expectRecoverySnapshot(t, sourceSnapshot, before)
	copied.expectInventory(name, "g", "confirmed", 379_000, 379_000, &count)
	beforeStock, err := copyStore.StockLot(ctx, inventoryOwner, lot.ID)
	if err != nil || beforeStock.RemainingQuantityMilli != 500_000 {
		t.Fatalf("lot before recovery = %+v: %v", beforeStock, err)
	}

	confirmed := recoveryCandidate{
		category: rehearsalMealPortion, account: inventoryOwner, mealID: meal.ID,
		debit:     StockDebit{LotID: lot.ID, QuantityMilli: 121_000, QuantityUnit: "g"},
		confirmed: true, physicalTime: spentAt,
	}
	review := confirmed
	review.mealID = reviewMeal.ID
	proseOnly := review
	proseOnly.debit = StockDebit{}
	proseOnly.confirmed = false
	foreignLot := review
	foreignLot.debit.LotID = foreign.ID
	foreignMeal := review
	foreignMeal.account = "other-owner"
	foreignMeal.debit.LotID = foreign.ID
	wrongUnit := review
	wrongUnit.debit.QuantityUnit = "piece"
	shortfall := review
	shortfall.debit.QuantityMilli = 501_000
	unknownTime := review
	unknownTime.physicalTime = time.Time{}
	beforeReceipt := review
	beforeReceipt.physicalTime = receivedAt.Add(-time.Minute)
	futureExpense := review
	futureExpense.physicalTime = time.Now().Add(time.Hour)
	deletedMeal := review
	deletedMeal.mealID = deleted.ID
	cooking, refund, waste := review, review, review
	cooking.category, refund.category, waste.category = "ingredients_for_cooking", "financial_refund", "waste"

	skipPlan := []struct {
		label     string
		candidate recoveryCandidate
		want      error
	}{
		{"purchase description without a confirmed link", proseOnly, errRecoveryEvidence},
		{"foreign lot", foreignLot, ErrStockLotNotFound},
		{"foreign meal", foreignMeal, ErrNotFound},
		{"incompatible unit", wrongUnit, ErrStockUnitMismatch},
		{"insufficient lot balance", shortfall, ErrInsufficientStock},
		{"missing physical time", unknownTime, errRecoveryEvidence},
		{"expense before receipt", beforeReceipt, errRecoveryChronology},
		{"expense in the future", futureExpense, errRecoveryChronology},
		{"deleted meal with a restored debit", deletedMeal, ErrNotFound},
		{"cooking ingredients", cooking, errRecoveryCategory},
		{"financial refund", refund, errRecoveryCategory},
		{"waste", waste, errRecoveryCategory},
	}
	first := before
	for run := 1; run <= 2; run++ {
		for _, item := range skipPlan {
			applied, err := applyRecoveryCandidate(ctx, copyStore, item.candidate)
			if applied || !errors.Is(err, item.want) {
				t.Fatalf("run %d plan entry %q applied=%t: got %v, want %v", run, item.label, applied, err, item.want)
			}
			if run == 1 {
				t.Logf("plan %s – %v", item.label, err)
			}
		}
		expectRecoverySnapshot(t, first, snapshotRecoveryRehearsal(t, copyPool))

		applied, err := applyRecoveryCandidate(ctx, copyStore, confirmed)
		if err != nil || applied != (run == 1) {
			t.Fatalf("run %d confirmed portion applied=%t: %v", run, applied, err)
		}
		after := snapshotRecoveryRehearsal(t, copyPool)
		if run == 1 {
			expectRecoverySnapshot(t, before, after, "inventory_lots", "meal_stock_debits")
			first = after
		} else {
			expectRecoverySnapshot(t, first, after)
		}
	}

	changedAmount, changedTime, changedLot := confirmed, confirmed, confirmed
	changedAmount.debit.QuantityMilli = 122_000
	changedTime.physicalTime = spentAt.Add(time.Minute)
	changedLot.debit.LotID = otherLot.ID
	for _, conflict := range []recoveryCandidate{changedAmount, changedTime, changedLot} {
		applied, err := applyRecoveryCandidate(ctx, copyStore, conflict)
		if applied || !errors.Is(err, errRecoveryConflict) {
			t.Fatalf("different confirmed link applied=%t: %v", applied, err)
		}
	}
	expectRecoverySnapshot(t, first, snapshotRecoveryRehearsal(t, copyPool))

	var activeDebits int
	var storedTime time.Time
	err = copyPool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM meal_stock_debits WHERE account_id=$1 AND restored_at IS NULL),
		debited_at FROM meal_stock_debits WHERE account_id=$1 AND meal_id=$2 AND lot_id=$3 AND quantity_milli=121000`,
		inventoryOwner, meal.ID, lot.ID).Scan(&activeDebits, &storedTime)
	if err != nil || activeDebits != 1 || !storedTime.Equal(spentAt) {
		t.Fatalf("want one active debit at %v: active=%d time=%v error=%v", spentAt, activeDebits, storedTime, err)
	}
	stock, err := copyStore.StockLot(ctx, inventoryOwner, lot.ID)
	if err != nil || stock.RemainingQuantityMilli != 379_000 {
		t.Fatalf("recovered lot = %+v: %v", stock, err)
	}
	copied.expectInventory(name, "g", "confirmed", 379_000, 379_000, &count)

	adjustment := copied.spend(lot, "discard-confirmed-waste", 20_000)
	if adjustment.RemainingQuantityMilli != 359_000 {
		t.Fatalf("waste changed lot incorrectly: %+v", adjustment)
	}
	copied.expectInventory(name, "g", "calculated", 359_000, 359_000, &count)
	expectRecoverySnapshot(t, first, snapshotRecoveryRehearsal(t, copyPool), "inventory_lots", "inventory_lot_adjustments")
	expectRecoverySnapshot(t, sourceSnapshot, snapshotRecoveryRehearsal(t, source.pool))
	savedComposition, err := copyStore.ProductComposition(ctx, inventoryOwner, product.ID, composition.ID)
	if err != nil || !reflect.DeepEqual(savedComposition, composition) {
		t.Fatalf("rehearsal changed the product composition: %+v: %v", savedComposition, err)
	}
	t.Log("Recovered one historical debit. Replay left it unchanged. The lot and current estimate reached 379 g, then 359 g after a separate waste adjustment. Source and food history stayed unchanged.")
}
