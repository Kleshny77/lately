package nutrition

import (
	"errors"
	"math"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const inventoryOwner = "inventory-owner"

type inventoryFixture struct {
	t        *testing.T
	store    *Store
	pool     *pgxpool.Pool
	receipts int
}

func openInventoryFixture(t *testing.T) *inventoryFixture {
	t.Helper()
	pool := openNutritionTestPool(t, t.Context())
	store := NewStore(pool)
	if err := store.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{inventoryOwner, "other-owner"} {
		if err := store.EnsureAccount(t.Context(), account); err != nil {
			t.Fatal(err)
		}
	}
	return &inventoryFixture{t: t, store: store, pool: pool}
}

func (f *inventoryFixture) receipt(account, name, unit string, amount int64, purchasedAt time.Time) Receipt {
	f.t.Helper()
	f.receipts++
	receipt, created, err := f.store.CreateReceipt(f.t.Context(), account, CreateReceipt{
		FiscalIdentity: FiscalReceiptIdentity{FN: "1", FD: strconv.Itoa(f.receipts), FP: "3"},
		PurchasedAt:    purchasedAt,
		Items:          []ReceiptItem{{Name: name, QuantityMilli: amount, QuantityUnit: unit, LineTotalKopecks: new(int64(12300))}},
	})
	if err != nil || !created {
		f.t.Fatalf("create receipt: %+v created=%t: %v", receipt, created, err)
	}
	return receipt
}

func (f *inventoryFixture) receive(account string, receipt Receipt, at time.Time) StockLot {
	f.t.Helper()
	lot, created, err := f.store.ReceiveStockLot(f.t.Context(), account, ReceiveStockLot{ReceiptID: receipt.ID, ItemPosition: 1})
	if err != nil || !created {
		f.t.Fatalf("receive lot: %+v created=%t: %v", lot, created, err)
	}
	if !at.IsZero() {
		if _, err := f.pool.Exec(f.t.Context(), `UPDATE inventory_lots SET received_at=$3 WHERE account_id=$1 AND id=$2`, account, lot.ID, at); err != nil {
			f.t.Fatal(err)
		}
	}
	return lot
}

func (f *inventoryFixture) count(name string, amount int64, countedAt time.Time) StockCount {
	f.t.Helper()
	count, created, err := f.store.CreateStockCount(f.t.Context(), inventoryOwner, CreateStockCount{
		Name: name, QuantityMilli: &amount, QuantityUnit: "piece", CountedAt: countedAt,
	})
	if err != nil || !created {
		f.t.Fatalf("count stock: %+v created=%t: %v", count, created, err)
	}
	return count
}

func (f *inventoryFixture) spend(lot StockLot, key string, amount int64) StockLotAdjustment {
	f.t.Helper()
	written, created, err := f.store.AdjustStockLot(f.t.Context(), inventoryOwner, key, lot.ID, AdjustStockLot{
		QuantityMilli: amount, QuantityUnit: lot.QuantityUnit,
	})
	if err != nil || !created {
		f.t.Fatalf("adjust lot: %+v created=%t: %v", written, created, err)
	}
	return written
}

func (f *inventoryFixture) consume(lot StockLot, key string, amount int64) Meal {
	f.t.Helper()
	meal, err := f.store.Create(f.t.Context(), inventoryOwner, key, CreateMeal{
		Name: "Тестовая порция", Date: "2026-11-24", Grams: 180,
		StockDebit: &StockDebit{LotID: lot.ID, QuantityMilli: amount, QuantityUnit: lot.QuantityUnit},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return meal
}

func (f *inventoryFixture) expectInventory(name, unit, status string, lower, upper int64, count *StockCount) {
	f.t.Helper()
	got, err := f.store.CurrentInventory(f.t.Context(), inventoryOwner, name, unit)
	if err != nil {
		f.t.Fatal(err)
	}
	want := CurrentInventory{Status: status, Name: name, QuantityUnit: unit, LastCount: count}
	if status != "unknown" {
		want.MinQuantityMilli, want.MaxQuantityMilli = &lower, &upper
		if lower > 0 {
			want.RecipeAvailableMilli = &lower
		}
	}
	if !reflect.DeepEqual(got, want) {
		f.t.Fatalf("inventory = %+v, want %+v for [%d,%d]", got, want, lower, upper)
	}
}

func TestCurrentInventoryCountsAndMovements(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	past := at.Add(-2 * time.Hour)
	const name = "Яйца куриные"
	f.receipt(inventoryOwner, name, "piece", 99000, past)
	f.expectInventory(name, "piece", "unknown", 0, 0, nil)
	old := f.receive(inventoryOwner, f.receipt(inventoryOwner, "ЯЙЦА   КУРИНЫЕ", "piece", 5000, past), at)

	earlierMeal := f.consume(old, "earlier-meal", 500)
	if _, err := f.pool.Exec(ctx, `UPDATE meal_stock_debits SET debited_at=$3 WHERE account_id=$1 AND meal_id=$2`,
		inventoryOwner, earlierMeal.ID, past); err != nil {
		t.Fatal(err)
	}
	f.spend(old, "count-time-adjustment", 500)
	if _, err := f.pool.Exec(ctx, `UPDATE inventory_lot_adjustments SET adjusted_at=$3 WHERE account_id=$1 AND operation_id=$2`,
		inventoryOwner, "count-time-adjustment", at); err != nil {
		t.Fatal(err)
	}
	f.expectInventory(name, "piece", "calculated", 4000, 4000, nil)
	f.count(name, 2000, past)
	count := f.count(name, 3000, at)
	f.expectInventory(name, "piece", "confirmed", 3000, 3000, &count)

	laterMeal := f.consume(old, "later-meal", 500)
	f.expectInventory(name, "piece", "calculated", 2500, 3000, &count)
	if err := f.store.Delete(ctx, inventoryOwner, "remove-later-meal", laterMeal.ID, laterMeal.Revision); err != nil {
		t.Fatal(err)
	}
	f.expectInventory(name, "piece", "confirmed", 3000, 3000, &count)
	f.spend(old, "later-adjustment", 750)
	f.expectInventory(name, "piece", "calculated", 2250, 2250, &count)

	freshReceipt := f.receipt(inventoryOwner, name, "piece", 2000, at.Add(time.Minute))
	fresh := f.receive(inventoryOwner, freshReceipt, time.Time{})
	f.consume(fresh, "fresh-meal", 500)
	f.expectInventory(name, "piece", "calculated", 3750, 3750, &count)

	lateReceipt := f.receipt(inventoryOwner, name, "piece", 4000, past)
	late := f.receive(inventoryOwner, lateReceipt, time.Time{})
	f.consume(late, "late-meal", 1000)
	f.spend(late, "late-adjustment", 500)
	f.expectInventory(name, "piece", "calculated", 2250, 6250, &count)

	f.receive("other-owner", f.receipt("other-owner", name, "piece", 9999, past), time.Time{})
	f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "g", 1234, past), time.Time{})
	f.receive(inventoryOwner, f.receipt(inventoryOwner, "Яйцо куриное", "piece", 1010, past), time.Time{})
	f.expectInventory("яЙЦА\u00a0КУРИНЫЕ", "piece", "calculated", 2250, 6250, &count)
	f.expectInventory(name, "g", "calculated", 1234, 1234, nil)
	f.expectInventory("Яйцо куриное", "piece", "calculated", 1010, 1010, nil)
}

func TestCurrentInventoryBoundsAndEmptyState(t *testing.T) {
	f := openInventoryFixture(t)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	past := at.Add(-time.Hour)

	for range 2 {
		f.receive(inventoryOwner, f.receipt(inventoryOwner, "Overflow", "piece", math.MaxInt64, past), time.Time{})
	}
	f.expectInventory("Overflow", "piece", "unknown", 0, 0, nil)
	overflow, err := f.store.ExplainCurrentStock(t.Context(), inventoryOwner, "Overflow", "piece")
	if err != nil || overflow.Status != "unknown" || overflow.MinQuantityMilli != nil || overflow.MaxQuantityMilli != nil ||
		!reflect.DeepEqual(overflow.Movements, []StockBalanceMovement{
			{Kind: "tracked_lot_balances", MinDeltaMilli: "18446744073709551614", MaxDeltaMilli: "18446744073709551614"},
		}) {
		t.Fatalf("overflow explanation = %+v: %v", overflow, err)
	}

	count := f.count("Large uncertain expenses", 3000, at)
	for _, operation := range []string{"large-first", "large-second"} {
		late := f.receive(inventoryOwner, f.receipt(inventoryOwner, count.Name, "piece", math.MaxInt64, past), time.Time{})
		f.spend(late, operation, math.MaxInt64)
	}
	f.expectInventory(count.Name, "piece", "calculated", 0, 3000, &count)
	clamped, err := f.store.ExplainCurrentStock(t.Context(), inventoryOwner, count.Name, "piece")
	if err != nil || !clamped.LowerClampedAtZero || clamped.MinQuantityMilli == nil || *clamped.MinQuantityMilli != "0" ||
		!reflect.DeepEqual(clamped.Movements, []StockBalanceMovement{
			{Kind: "ambiguous_late_lot", MinDeltaMilli: "-18446744073709551614", MaxDeltaMilli: "0"},
		}) {
		t.Fatalf("clamped explanation = %+v: %v", clamped, err)
	}

	negative := f.count("Negative", 1000, at)
	old := f.receive(inventoryOwner, f.receipt(inventoryOwner, negative.Name, "piece", 2000, past), at)
	f.spend(old, "too-few-counted", 1200)
	f.expectInventory(negative.Name, "piece", "unknown", 0, 0, &negative)

	zero := f.count("Zero after count", 1000, at)
	zeroLot := f.receive(inventoryOwner, f.receipt(inventoryOwner, zero.Name, "piece", 2000, past), at)
	f.spend(zeroLot, "finish-counted-stock", 1000)
	f.expectInventory(zero.Name, "piece", "empty", 0, 0, &zero)
	emptyCount := f.count("Empty count", 0, at)
	f.expectInventory(emptyCount.Name, "piece", "empty", 0, 0, &emptyCount)

	one := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Without count", "piece", 1000, past), time.Time{})
	f.spend(one, "empty-without-count", 1000)
	f.expectInventory("Without count", "piece", "empty", 0, 0, nil)
}

func TestStockLotAdjustmentsAreAtomicAndIdempotent(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	past := time.Now().Add(-time.Hour)
	lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый творог", "piece", 2000, past), time.Time{})
	secondLot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый творог", "piece", 1500, past), time.Time{})
	foreignLot := f.receive("other-owner", f.receipt("other-owner", "Тестовый творог", "piece", 3000, past), time.Time{})
	if _, err := f.store.Create(ctx, inventoryOwner, "same-key", CreateMeal{Name: "Тестовая еда", Date: "2026-11-24", Grams: 180}); err != nil {
		t.Fatal(err)
	}
	before, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		adjustment StockLotAdjustment
		created    bool
		err        error
	}
	results := make(chan result, 2)
	submit := func(operation string, amount int64) {
		written, created, err := f.store.AdjustStockLot(ctx, inventoryOwner, operation, lot.ID, AdjustStockLot{QuantityMilli: amount, QuantityUnit: "piece"})
		results <- result{adjustment: written, created: created, err: err}
	}
	for range 2 {
		go submit("same-key", 500)
	}
	first, replay := <-results, <-results
	if !first.created {
		first, replay = replay, first
	}
	if !first.created || replay.created || first.err != nil || replay.err != nil || first.adjustment != replay.adjustment ||
		first.adjustment.LotID != lot.ID || first.adjustment.QuantityMilli != 500 || first.adjustment.QuantityUnit != "piece" ||
		first.adjustment.AdjustedAt.IsZero() || first.adjustment.RemainingQuantityMilli != 1500 {
		t.Fatalf("concurrent replay: first=%+v replay=%+v", first, replay)
	}

	go submit("separate-first", 1000)
	go submit("separate-second", 1000)
	winner, loser := <-results, <-results
	if !winner.created {
		winner, loser = loser, winner
	}
	if !winner.created || winner.err != nil || winner.adjustment.RemainingQuantityMilli != 500 ||
		loser.created || !errors.Is(loser.err, ErrInsufficientStock) {
		t.Fatalf("concurrent distinct keys: winner=%+v loser=%+v", winner, loser)
	}
	submit("same-key", 500)
	afterOtherDebit := <-results
	if afterOtherDebit.created || afterOtherDebit.err != nil || afterOtherDebit.adjustment != first.adjustment {
		t.Fatalf("replay did not preserve original response: %+v", afterOtherDebit)
	}

	for _, test := range []struct {
		key, lotID, unit string
		amount           int64
		err              error
	}{
		{"same-key", lot.ID, "piece", 501, ErrOperationReuse},
		{"same-key", secondLot.ID, "piece", 500, ErrOperationReuse},
		{"same-key", lot.ID, "ml", 500, ErrOperationReuse},
		{"unknown", "ac287016-4f2b-4b15-8b44-80394af36c33", "piece", 500, ErrStockLotNotFound},
		{"foreign", foreignLot.ID, "piece", 500, ErrStockLotNotFound},
		{"wrong-unit", lot.ID, "g", 500, ErrStockUnitMismatch},
		{"too-much", lot.ID, "piece", 501, ErrInsufficientStock},
		{"bad-unit", lot.ID, "kg", 500, InvalidStockInput{Field: "quantity_unit"}},
		{"nonpositive", lot.ID, "piece", 0, InvalidStockInput{Field: "quantity_milli"}},
	} {
		_, created, err := f.store.AdjustStockLot(ctx, inventoryOwner, test.key, test.lotID, AdjustStockLot{QuantityMilli: test.amount, QuantityUnit: test.unit})
		if created || !errors.Is(err, test.err) {
			t.Fatalf("adjustment %q created=%t error=%v, want %v", test.key, created, err, test.err)
		}
	}

	if _, err := f.pool.Exec(ctx, `ALTER TABLE inventory_lot_adjustments ADD CONSTRAINT reject_test_write CHECK (operation_id <> 'fail-insert')`); err != nil {
		t.Fatal(err)
	}
	if _, created, err := f.store.AdjustStockLot(ctx, inventoryOwner, "fail-insert", lot.ID, AdjustStockLot{QuantityMilli: 500, QuantityUnit: "piece"}); created || err == nil {
		t.Fatal("unexpected success with a rejected adjustment insert")
	}
	saved, err := f.store.StockLot(ctx, inventoryOwner, lot.ID)
	if err != nil || saved.RemainingQuantityMilli != 500 {
		t.Fatalf("adjustment rollback changed remainder: %+v: %v", saved, err)
	}
	after, err := f.store.Snapshot(ctx, inventoryOwner)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("adjustments changed the meal snapshot from %+v to %+v: %v", before, after, err)
	}
	var adjustments, mealDebits int
	err = f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM inventory_lot_adjustments),
		(SELECT count(*) FROM meal_stock_debits)`).Scan(&adjustments, &mealDebits)
	if err != nil || adjustments != 2 || mealDebits != 0 {
		t.Fatalf("want two adjustments and no meal debits, got %d and %d: %v", adjustments, mealDebits, err)
	}
}
