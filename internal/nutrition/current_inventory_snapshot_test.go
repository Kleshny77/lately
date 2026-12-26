package nutrition

import (
	"encoding/json"
	"slices"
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

func TestCompactEnergyDrinkSugarLabels(t *testing.T) {
	sugarFree := func(name string) stockProductEvidence { return stockProductEvidence{lotName: name} }
	variant := func(brand, name string) stockProductEvidence {
		var product Product
		product.Name = "Энергетик Ягода"
		product.Identity = &ProductIdentity{Variant: &ProductVariant{
			Brand: brand, Name: name, PackageUnit: "ml", PackageQuantityMilli: 450000,
		}}
		return stockProductEvidence{product: product}
	}
	contradictory := variant("Проба", "Ягода Zero")
	contradictory.lotName = "Энергетик Ягода с сахаром"
	if !compactStockSugarConflict(contradictory) {
		t.Fatal("contradictory sources must keep the lot unavailable in generic search")
	}
	brandOnly := variant("Zero Sugar", "Ягода")
	brandOnly.product.Name = "Энергетик Ягода Zero Sugar"
	caffeineVariant := variant("Проба", "Zero Caffeine")
	caffeineVariant.product.Name = "Энергетик Ягода Zero"
	for _, spec := range []struct {
		query string
		row   stockProductEvidence
		match bool
	}{
		{"энергос без сахара", sugarFree("Энергетик Ягода зеро"), true},
		{"энергос без сахара", sugarFree("Энергетик Ягода Zero 450 мл"), true},
		{"энергос зеро", sugarFree("Энергетик Ягода без сахара"), true},
		{"энергетик без сахара", sugarFree("Энергетический напиток Sugar Free"), true},
		{"энергетик без сахара", sugarFree("Энергетический напиток Zero Sugar"), true},
		{"энергос ягода без сахара 450 мл", variant("Проба", "Ягода Zero"), true},
		{"энергос вишня без сахара 450 мл", variant("Проба", "Ягода Zero"), false},
		{"энергос ягода без сахара 500 мл", variant("Проба", "Ягода Zero"), false},
		{"энергос без сахара", sugarFree("Энергетик Ягода с сахаром"), false},
		{"энергос без сахара", sugarFree("Энергетик Ягода Zero Caffeine"), false},
		{"энергос без сахара", sugarFree("Энергетик Ягода Caffeine Zero"), false},
		{"энергос без сахара", variant("Zero", "Ягода"), false},
		{"энергос без сахара", variant("Zero", "Ягода Zero"), false},
		{"энергос без сахара", sugarFree("Энергетик Ягода не без сахара"), false},
		{"энергос не без сахара", sugarFree("Энергетик Ягода Zero"), false},
		{"энергос без сахара", contradictory, false},
		{"энергос без сахара", brandOnly, false},
		{"энергос без сахара", caffeineVariant, false},
		{"мармелад zero", sugarFree("Мармелад Zero"), true},
		{"мармелад без сахара", sugarFree("Мармелад Zero"), false},
	} {
		query, err := parsePurchasedProductQuery(spec.query)
		if err != nil {
			t.Fatal(err)
		}
		query.terms = normalizeStockWords(query.terms)
		if got := compactStockMatches(query, spec.row); got != spec.match {
			t.Errorf("%q / %+v: matched=%v, want %v", spec.query, spec.row, got, spec.match)
		}
	}
}

func TestCompactEnergyDrinkSugarLabelsRespectPhysicalCount(t *testing.T) {
	f := openInventoryFixture(t)
	at := time.Now().Add(-time.Hour)
	old := f.receive(inventoryOwner, f.receipt(inventoryOwner, "Тестовый энергетик зеро", "piece", 2000, at), at)
	f.count("Тестовый энергетик без сахара", 0, at.Add(time.Minute))
	got, err := f.store.ReadCurrentInventory(t.Context(), inventoryOwner, CurrentInventoryRequest{
		Query: "энергос без сахара",
	})
	if err != nil || len(got.Items) != 0 || got.Status != "needs_check" {
		t.Fatalf("zero-count lot %s must not return to available stock: %+v, %v", old.ID, got, err)
	}
}

func TestCompactEnergyDrinkSugarConflictWithinSource(t *testing.T) {
	variant := func(brand, name string) *ProductVariant {
		return &ProductVariant{Brand: brand, Name: name, PackageUnit: "ml", PackageQuantityMilli: 450000}
	}
	for _, spec := range []struct {
		name     string
		variant  *ProductVariant
		conflict bool
	}{
		{"Энергетик Ягода без сахара", variant("Проба", "Ягода с сахаром"), true},
		{"Энергетик Ягода с сахаром", variant("Проба", "Ягода без сахара"), true},
		{"Энергетик Ягода Zero", variant("Проба", "Ягода с сахаром"), true},
		{"Энергетик Ягода с сахаром", variant("Проба", "Ягода Zero"), true},
		{"Энергетик Ягода Zero", variant("Проба", "Ягода с сахаром, Zero Caffeine"), false},
		{"Энергетик Ягода Zero Sugar", variant("Zero Sugar", "Ягода с сахаром"), false},
		{"Энергетик Ягода без сахара", variant("Проба", "Ягода без сахара"), false},
		{"Мармелад без сахара", variant("Проба", "Ягода с сахаром"), false},
	} {
		if got := compactStockSugarConflictWithinSource(spec.name, spec.variant); got != spec.conflict {
			t.Errorf("%q / %+v: conflict=%v, want %v", spec.name, spec.variant, got, spec.conflict)
		}
	}
}

func TestCompactEnergyDrinkConflictingSourceExcludedFromStock(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	at := time.Now().Add(-time.Hour)
	cardInput := CreateProduct{
		Name: "Тестовый энергетик ягодный без сахара",
		Identity: &ProductIdentity{Variant: &ProductVariant{
			Brand: "Проба", Name: "Ягода с сахаром", PackageUnit: "ml", PackageQuantityMilli: 450000,
		}},
	}
	cardLot := requireManualPurchase(t, f, "conflicting-card", manualPurchaseInput(&cardInput, at))
	receipt, created, err := f.store.CreateReceipt(ctx, inventoryOwner, CreateReceipt{
		FiscalIdentity: FiscalReceiptIdentity{FN: "1", FD: "1", FP: "3"},
		PurchasedAt:    at,
		Items: []ReceiptItem{{
			Name:          "Тестовый энергетик вишневый с сахаром",
			QuantityMilli: 1000, QuantityUnit: "piece", LineTotalKopecks: new(int64(10000)),
			Identity: &ProductIdentity{Variant: &ProductVariant{
				Brand: "Проба", Name: "Вишня Zero", PackageUnit: "ml", PackageQuantityMilli: 330000,
			}},
		}},
	})
	if err != nil || !created {
		t.Fatalf("seed receipt: created=%t: %v", created, err)
	}
	receiptLot := f.receive(inventoryOwner, receipt, at)
	for _, command := range []CurrentInventoryRequest{{}, {Query: "энергос"}} {
		got, err := f.store.ReadCurrentInventory(ctx, inventoryOwner, command)
		if err != nil || len(got.Items) != 0 || got.Status != "needs_check" || !slices.Contains(got.CheckReasons, "package_conflict") {
			t.Fatalf("conflicting lots must be excluded for %+v: %+v, %v", command, got, err)
		}
	}
	for _, lot := range []StockLot{cardLot, receiptLot} {
		stored, err := f.store.StockLot(ctx, inventoryOwner, lot.ID)
		if err != nil || stored.RemainingQuantityMilli != lot.RemainingQuantityMilli {
			t.Fatalf("read must preserve physical quantity for %s: %+v, %v", lot.ID, stored, err)
		}
	}
}
