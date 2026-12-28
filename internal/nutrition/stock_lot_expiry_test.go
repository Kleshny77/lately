package nutrition

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestSetStockLotExpiryPreservesReceiptAndMovements(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	receipt := f.receipt(inventoryOwner, "Тестовый чай", "piece", 3000, time.Now().Add(-time.Hour))
	lot := f.receive(inventoryOwner, receipt, time.Time{})
	f.spend(lot, "previous-adjustment", 1000)
	original, err := f.store.StockLot(ctx, inventoryOwner, lot.ID)
	if err != nil || original.ExpiresOn != nil || original.RemainingQuantityMilli != 2000 {
		t.Fatalf("seed lot = %+v, %v", original, err)
	}
	before := snapshotRecoveryRehearsal(t, f.pool)
	for _, invalid := range []string{"", "2025-02-29", "2024-2-29", "0000-01-01", "10000-01-01", " 2024-02-29"} {
		for _, test := range []struct {
			input SetStockLotExpiry
			field string
		}{
			{SetStockLotExpiry{ExpiresOn: &invalid}, "expires_on"},
			{SetStockLotExpiry{ExpectedExpiresOn: &invalid}, "expected_expires_on"},
		} {
			if _, err := f.store.SetStockLotExpiry(ctx, inventoryOwner, lot.ID, test.input); !errors.Is(err, InvalidStockInput{Field: test.field}) {
				t.Fatalf("noncanonical date in %s accepted: %v", test.field, err)
			}
		}
	}
	input := SetStockLotExpiry{ExpiresOn: new("2024-02-29")}
	if _, err := f.store.SetStockLotExpiry(ctx, "other-owner", lot.ID, input); !errors.Is(err, ErrStockLotNotFound) {
		t.Fatalf("other account updated the expiry: %v", err)
	}
	want := original
	want.ExpiresOn = input.ExpiresOn
	for range 2 {
		got, err := f.store.SetStockLotExpiry(ctx, inventoryOwner, lot.ID, input)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("set or exact replay = %+v, %v", got, err)
		}
	}
	if _, err := f.store.SetStockLotExpiry(ctx, inventoryOwner, lot.ID, SetStockLotExpiry{ExpiresOn: new("2024-03-01")}); !errors.Is(err, ErrStockLotExpiryConflict) {
		t.Fatalf("stale expected expiry overwrote a newer value: %v", err)
	}
	reopened := NewStore(f.pool)
	got, created, err := reopened.ReceiveStockLot(ctx, inventoryOwner, ReceiveStockLot{ReceiptID: receipt.ID, ItemPosition: 1})
	if err != nil || created || !reflect.DeepEqual(got, want) {
		t.Fatalf("receipt replay = %+v, created=%t, %v", got, created, err)
	}
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, f.pool), "inventory_lots")

	for range 2 {
		got, err := reopened.SetStockLotExpiry(ctx, inventoryOwner, lot.ID, SetStockLotExpiry{ExpectedExpiresOn: want.ExpiresOn})
		if err != nil || !reflect.DeepEqual(got, original) {
			t.Fatalf("clear or repeat clear = %+v, %v", got, err)
		}
	}
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, f.pool))
}

func TestSetStockLotExpiryConcurrentManualLot(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	input := manualPurchaseInput(new(manualPurchaseProduct()), time.Now().Add(-time.Hour))
	lot := requireManualPurchase(t, f, "manual-expiry", input)
	if lot.ExpiresOn != nil {
		t.Fatalf("new manual lot has a prefilled expiry: %+v", lot)
	}
	type result struct {
		lot StockLot
		err error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, date := range []string{"2024-03-01", "2024-03-02"} {
		go func() {
			<-start
			got, err := NewStore(f.pool).SetStockLotExpiry(ctx, inventoryOwner, lot.ID, SetStockLotExpiry{ExpiresOn: &date})
			results <- result{lot: got, err: err}
		}()
	}
	close(start)
	var winner StockLot
	conflicts := 0
	for range 2 {
		got := <-results
		switch {
		case got.err == nil:
			winner = got.lot
		case errors.Is(got.err, ErrStockLotExpiryConflict):
			conflicts++
		default:
			t.Fatal(got.err)
		}
	}
	got, created, err := f.store.ReceiveManualStockLot(ctx, inventoryOwner, "manual-expiry", input)
	if err != nil || created || conflicts != 1 || winner.ExpiresOn == nil || !reflect.DeepEqual(got, winner) {
		t.Fatalf("manual replay = %+v, created=%t conflicts=%d, %v", got, created, conflicts, err)
	}
	observed, err := NewStore(f.pool).StockLot(ctx, inventoryOwner, lot.ID)
	if err != nil || !reflect.DeepEqual(observed, winner) {
		t.Fatalf("reopened store did not read the winning lot: %+v, %v", observed, err)
	}
}

func TestUpgradeStockLotExpiryFromVersionThirty(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 30)
	store := NewStore(pool)
	if err := store.EnsureAccount(ctx, inventoryOwner); err != nil {
		t.Fatal(err)
	}
	f := inventoryFixture{t: t, store: store, pool: pool}
	at := time.Now().Add(-time.Hour)
	receipt := f.receiptBeforeNutrientSearch(inventoryOwner, "Тестовый чай", "piece", 3000, at)
	lot := f.receiveBeforeNutrientSearch(inventoryOwner, receipt, time.Time{})
	f.spend(lot, "previous-adjustment", 1000)
	lot.RemainingQuantityMilli = 2000
	before := snapshotRecoveryRehearsal(t, pool)
	for range 2 {
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var version int
	var projected string
	var expiryUnset bool
	err := pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		jsonb_agg(to_jsonb(l) - ARRAY['expires_on', 'bundle_parent_lot_id', 'finished_at'] ORDER BY to_jsonb(l) - ARRAY['expires_on', 'bundle_parent_lot_id', 'finished_at'])::text,
		bool_and(expires_on IS NULL AND bundle_parent_lot_id IS NULL AND finished_at IS NULL) FROM inventory_lots l`).Scan(&version, &projected, &expiryUnset)
	if err != nil || version != latestNutritionTestSchema || !expiryUnset {
		t.Fatalf("migrated expiry should be absent, version=%d, error=%v", version, err)
	}
	after := snapshotRecoveryRehearsal(t, pool)
	after["inventory_lots"] = projected
	expectRecoverySnapshot(t, before, after)
	got, created, err := store.ReceiveStockLot(ctx, inventoryOwner, ReceiveStockLot{ReceiptID: receipt.ID, ItemPosition: 1})
	if err != nil || created || !reflect.DeepEqual(got, lot) {
		t.Fatalf("legacy receipt lot after migration = %+v, created=%t, %v", got, created, err)
	}
}
