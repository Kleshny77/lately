package nutrition

import (
	"encoding/json"
	"testing"
	"time"
)

func TestCompactInventoryRevisionAndLargePurchaseHistory(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	at := time.Now().Add(-time.Hour)
	// The receipt history includes formally received lots that have already
	// reached zero. Neither should be enumerated as a current lot.
	const history = 12000
	if _, err := f.pool.Exec(ctx, `WITH history AS (
		INSERT INTO food_receipts (account_id, fn, fd, fp, purchased_at, store_name)
		SELECT $1, '19', n::text, '3', $2::timestamptz - interval '100 days', ''
		FROM generate_series(1, $3::integer) n RETURNING id, fd
	), items AS (
		INSERT INTO food_receipt_items (account_id, receipt_id, position, name, quantity_milli, quantity_unit)
		SELECT $1,id,1,'Синтетический энергетик старый',1000,'piece' FROM history
		RETURNING receipt_id, position
	)
	INSERT INTO inventory_lots (account_id, receipt_id, item_position, received_quantity_milli, remaining_quantity_milli, quantity_unit, received_at)
	SELECT $1,items.receipt_id,items.position,1000,0,'piece',$2::timestamptz - interval '100 days'
	FROM items JOIN history ON history.id=items.receipt_id WHERE history.fd::integer <= $3::integer / 2`,
		inventoryOwner, at, history); err != nil {
		t.Fatal(err)
	}
	stale := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый энергетик сахарный", "piece", 1000, at.Add(-time.Hour)), at.Add(-time.Hour))
	f.count("Тестовый энергетик сахарный", 0, at.Add(-time.Minute))
	fresh := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый энергетик ягодный", "piece", 2000, at), at)
	read := func(command CurrentInventoryRequest) CurrentInventorySnapshot {
		t.Helper()
		got, err := f.store.ReadCurrentInventory(ctx, inventoryOwner, command)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	start := time.Now()
	list := read(CurrentInventoryRequest{})
	listDuration := time.Since(start)
	start = time.Now()
	found := read(CurrentInventoryRequest{Query: "энергетический напиток"})
	searchDuration := time.Since(start)
	encoded, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d historical purchases, %d depleted lots: list %s, search %s, list JSON %d bytes", history, history/2, listDuration, searchDuration, len(encoded))
	if list.Revision != found.Revision || len(list.Items) != 1 || len(found.Items) != 1 ||
		found.Items[0].LotID != fresh.ID || found.Items[0].QuantityMilli != "2000" || found.Items[0].IdentityStatus != "unverified" ||
		found.Items[0].ProductID != "" || found.Status != "needs_check" || len(encoded) > 1024 {
		t.Fatalf("available receipt projection: list=%+v search=%+v", list, found)
	}
	if found := read(CurrentInventoryRequest{Query: "энергоса сахарный"}); len(found.Items) != 0 || !found.NeedsCheck {
		t.Fatalf("old covered lot %s appeared as current: %+v", stale.ID, found)
	}
	f.spend(fresh, "one-used", 1000)
	if mismatch := read(CurrentInventoryRequest{ExpectedRevision: list.Revision}); mismatch.Status != "revision_changed" ||
		mismatch.Revision == list.Revision || len(mismatch.Items) != 0 {
		t.Fatalf("modified lot accepted a stale page revision: %+v", mismatch)
	}
	if got := read(CurrentInventoryRequest{Query: "энергос"}); len(got.Items) != 1 || got.Items[0].QuantityMilli != "1000" {
		t.Fatalf("updated quantity = %+v", got)
	}
}

func TestCompactEnergyDrinkAliasesExcludeOtherProducts(t *testing.T) {
	for _, raw := range []string{"энергос", "энергетика", "энергетического напитка"} {
		query, err := parsePurchasedProductQuery(raw)
		if err != nil {
			t.Fatal(err)
		}
		query.terms = normalizeStockWords(query.terms)
		if compactStockMatches(query, stockProductEvidence{lotName: "Энергетический мармелад"}) ||
			!compactStockMatches(query, stockProductEvidence{lotName: "Энергетический напиток ягодный"}) {
			t.Fatalf("query %q confused drink with unrelated goods", raw)
		}
	}
}
