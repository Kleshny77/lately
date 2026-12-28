package nutrition

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestStockBundleCountConflictRollsBackOpening(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	purchased := time.Now().Add(-2 * time.Hour).Truncate(time.Microsecond)
	parent := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый набор", "g", 120000, purchased), time.Time{})
	spread, err := f.store.CreateProduct(ctx, inventoryOwner, "Тестовая намазка")
	if err != nil {
		t.Fatal(err)
	}
	crackers, err := f.store.CreateProduct(ctx, inventoryOwner, "Тестовые крекеры")
	if err != nil {
		t.Fatal(err)
	}
	input := OpenStockBundleInput{Components: []StockBundleComponent{
		{ProductID: spread.ID, QuantityMilli: 100000, QuantityUnit: "g"},
		{ProductID: crackers.ID, QuantityMilli: 20000, QuantityUnit: "g"},
	}}
	if _, created, err := f.store.CreateStockCount(ctx, inventoryOwner, CreateStockCount{
		Name: crackers.Name, QuantityMilli: new(int64(25000)), QuantityUnit: "g", CountedAt: purchased.Add(time.Hour),
	}); err != nil || !created {
		t.Fatalf("seed count: created=%t err=%v", created, err)
	}

	if _, created, err := f.store.OpenStockBundle(ctx, inventoryOwner, "count-conflict", parent.ID, input); created || !errors.Is(err, ErrStockLotNeedsCountCheck) {
		t.Fatalf("open covered bundle: created=%t err=%v", created, err)
	}
	current, err := f.store.StockLot(ctx, inventoryOwner, parent.ID)
	if err != nil || current.RemainingQuantityMilli != 120000 {
		t.Fatalf("parent after rollback: %+v err=%v", current, err)
	}
	var children, receipts int
	if err := f.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM inventory_lots WHERE account_id=$1 AND bundle_parent_lot_id=$2),
		(SELECT count(*) FROM stock_package_operations WHERE account_id=$1)`, inventoryOwner, parent.ID).Scan(&children, &receipts); err != nil || children != 0 || receipts != 0 {
		t.Fatalf("rollback left children=%d receipts=%d err=%v", children, receipts, err)
	}
}

func TestFinishedStockLotStaysEmptyAfterDeletingEarlierMeal(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	purchased := time.Now().Add(-time.Hour)
	pack := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовые снеки", "piece", 5000, purchased), purchased)
	meal := f.consume(pack, "eat-known-pieces", 2000)
	knownSpend := purchased.Add(30 * time.Minute)
	if _, err := f.pool.Exec(ctx, `UPDATE meal_stock_debits SET spent_not_before=$3, spent_not_after=$3
		WHERE account_id=$1 AND meal_id=$2`, inventoryOwner, meal.ID, knownSpend); err != nil {
		t.Fatal(err)
	}
	finished, created, err := f.store.FinishStockLot(ctx, inventoryOwner, "finish-pack", pack.ID)
	if err != nil || !created || finished.LotID != pack.ID || finished.FinishedAt.IsZero() {
		t.Fatalf("finish: %+v created=%t err=%v", finished, created, err)
	}
	if err := f.store.Delete(ctx, inventoryOwner, "delete-earlier-meal", meal.ID, meal.Revision); err != nil {
		t.Fatal(err)
	}
	got, err := f.store.StockLot(ctx, inventoryOwner, pack.ID)
	if err != nil || got.RemainingQuantityMilli != 0 || got.FinishedAt == nil || !got.FinishedAt.Equal(finished.FinishedAt) {
		t.Fatalf("closed pack after meal deletion: %+v err=%v", got, err)
	}
	f.expectInventory("Тестовые снеки", "piece", "empty", 0, 0, nil)
	count := f.count("Тестовые снеки", 5000, purchased.Add(15*time.Minute))
	f.expectInventory("Тестовые снеки", "piece", "empty", 0, 0, &count)
	replay, created, err := f.store.FinishStockLot(ctx, inventoryOwner, "finish-pack", pack.ID)
	if err != nil || created || !reflect.DeepEqual(replay, finished) {
		t.Fatalf("finish replay: %+v created=%t err=%v", replay, created, err)
	}
	if _, created, err := f.store.FinishStockLot(ctx, inventoryOwner, "finish-pack-again", pack.ID); created || !errors.Is(err, ErrStockLotAlreadyFinished) {
		t.Fatalf("second finish: created=%t err=%v", created, err)
	}
}

func TestStockBundleAliasCountBlocksOpeningButAllowsFinish(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	at := time.Now().Add(-time.Hour)
	lot := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый энергетик зеро", "piece", 2000, at), at)
	f.count("Тестовый энергетик без сахара", 0, at.Add(time.Minute))
	first, err := f.store.CreateProduct(ctx, inventoryOwner, "Тестовый компонент один")
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.store.CreateProduct(ctx, inventoryOwner, "Тестовый компонент два")
	if err != nil {
		t.Fatal(err)
	}
	input := OpenStockBundleInput{Components: []StockBundleComponent{{ProductID: first.ID, QuantityMilli: 1000, QuantityUnit: "piece"}, {ProductID: second.ID, QuantityMilli: 1000, QuantityUnit: "piece"}}}
	if _, created, err := f.store.OpenStockBundle(ctx, inventoryOwner, "open-alias", lot.ID, input); created || !errors.Is(err, ErrStockLotNeedsCountCheck) {
		t.Fatalf("covered lot opened: %t %v", created, err)
	}
	saved, err := f.store.StockLot(ctx, inventoryOwner, lot.ID)
	if err != nil || saved.RemainingQuantityMilli != 2000 {
		t.Fatalf("changed covered lot: %+v %v", saved, err)
	}
	if _, created, err := f.store.FinishStockLot(ctx, inventoryOwner, "finish-alias", lot.ID); err != nil || !created {
		t.Fatalf("could not close covered lot: %t %v", created, err)
	}
}
