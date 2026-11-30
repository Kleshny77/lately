package nutrition

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func setTestLotExpiry(t *testing.T, store *Store, owner string, lot StockLot, day string) StockLot {
	t.Helper()
	updated, err := store.SetStockLotExpiry(t.Context(), owner, lot.ID, SetStockLotExpiry{
		ExpiresOn: &day, ExpectedExpiresOn: lot.ExpiresOn,
	})
	if err != nil {
		t.Fatal(err)
	}
	return updated
}

func expectRecipeInventory(t *testing.T, store *Store, at time.Time, name, status string, low, high int64, recipe *int64, count *StockCount) {
	t.Helper()
	got, err := store.currentInventory(t.Context(), inventoryOwner, name, "piece", at)
	want := CurrentInventory{
		Name: name, QuantityUnit: "piece", Status: status,
		MinQuantityMilli: &low, MaxQuantityMilli: &high, RecipeAvailableMilli: recipe, LastCount: count,
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		t.Fatalf("inventory = %s, want %s: %v", gotJSON, wantJSON, err)
	}
}

func TestRecipeStockExpiryUsesInventoryDayAndRemainingLots(t *testing.T) {
	f := openInventoryFixture(t)
	location, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		t.Fatal(err)
	}
	store := NewStoreWithStockLocation(f.pool, location)
	y, m, d := time.Now().In(location).Date()
	midnight := time.Date(y, m, d+1, 0, 0, 0, 0, location)
	earlier := time.Now().Add(-time.Hour)
	const name = "Тестовые яйца"
	due := f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "piece", 2000, earlier), time.Time{})
	setTestLotExpiry(t, store, inventoryOwner, due, midnight.AddDate(0, 0, -1).Format(time.DateOnly))
	f.consume(due, "one-portion-from-due-lot", 500)
	f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "piece", 500, earlier), time.Time{})
	fresh := f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "piece", 1000, earlier), time.Time{})
	setTestLotExpiry(t, store, inventoryOwner, fresh, midnight.AddDate(0, 0, 1).Format(time.DateOnly))
	expectRecipeInventory(t, store, midnight.Add(-time.Nanosecond), name, "calculated", 3000, 3000, new(int64(3000)), nil)
	expectRecipeInventory(t, store, midnight, name, "calculated", 3000, 3000, new(int64(1500)), nil)
}

func TestRecipeStockExpiryWithExactCount(t *testing.T) {
	for _, spec := range []struct {
		name        string
		late        bool
		upperSpread int64
	}{
		{"registered before count", false, 0},
		{"registered after count", true, 1000},
	} {
		t.Run(spec.name, func(t *testing.T) {
			f := openInventoryFixture(t)
			ctx := t.Context()
			now := time.Now()
			countedAt := now.Add(-time.Hour).Truncate(time.Microsecond)
			purchasedAt := countedAt.Add(-time.Hour)
			receivedAt := purchasedAt
			if spec.late {
				receivedAt = time.Time{}
			}
			const name = "Печенье тестовое"
			count := f.count(name, 4000, countedAt)
			old := f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "piece", 1000, purchasedAt), receivedAt)
			old = setTestLotExpiry(t, f.store, inventoryOwner, old, "2000-01-01")
			status := "confirmed"
			if spec.late {
				status = "calculated"
			}
			expectRecipeInventory(t, f.store, now, name, status, 4000, 4000+spec.upperSpread, nil, &count)

			after := countedAt.Add(time.Minute)
			newLot := f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "piece", 2000, after), time.Time{})
			f.consume(newLot, "confirmed-use-after-count", 500)
			expiredLot := f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "piece", 1000, after), time.Time{})
			setTestLotExpiry(t, f.store, inventoryOwner, expiredLot, "2000-01-01")
			expectRecipeInventory(t, f.store, now, name, "calculated", 6500, 6500+spec.upperSpread, new(int64(1500)), &count)

			if _, err := f.store.SetStockLotExpiry(ctx, inventoryOwner, old.ID, SetStockLotExpiry{ExpectedExpiresOn: old.ExpiresOn}); err != nil {
				t.Fatal(err)
			}
			expectRecipeInventory(t, f.store, now, name, "calculated", 6500, 6500+spec.upperSpread, new(int64(5500)), &count)
		})
	}
}

func TestRecipeStockExpiryWithBroadCount(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	now := time.Now()
	countedAt := now.Add(-time.Hour).Truncate(time.Microsecond)
	purchasedAt := countedAt.Add(-time.Hour)
	const name = "Йогурт 180 г"
	count := f.count(name, 4000, countedAt)
	receiveVariant := func(owner, operation string, size int64) StockLot {
		t.Helper()
		product, err := f.store.CreateProductCard(ctx, owner, CreateProduct{
			Name: "Йогурт Север",
			Identity: &ProductIdentity{Variant: &ProductVariant{
				Brand: "Север", Name: "Йогурт", PackageQuantityMilli: size, PackageUnit: "g",
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		lot, created, err := f.store.ReceiveManualStockLot(ctx, owner, operation, CreateManualStockLot{
			ProductID: product.ID, QuantityMilli: 1000, QuantityUnit: "g", PurchasedAt: purchasedAt,
		})
		if err != nil || !created {
			t.Fatalf("receive variant = %+v, created=%t, %v", lot, created, err)
		}
		return setTestLotExpiry(t, f.store, owner, lot, "2000-01-01")
	}
	receiveVariant("other-owner", "foreign", 180_000)
	receiveVariant(inventoryOwner, "wrong-package", 200_000)
	expectRecipeInventory(t, f.store, now, name, "confirmed", 4000, 4000, new(int64(4000)), &count)

	possible := receiveVariant(inventoryOwner, "matching-package", 180_000)
	expectRecipeInventory(t, f.store, now, name, "confirmed", 4000, 4000, nil, &count)
	old := f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "piece", 6000, purchasedAt), purchasedAt)
	after := countedAt.Add(time.Minute)
	f.receive(inventoryOwner, f.receipt(inventoryOwner, name, "piece", 2000, after), time.Time{})
	expectRecipeInventory(t, f.store, now, name, "calculated", 6000, 6000, new(int64(2000)), &count)
	f.spend(old, "confirmed-adjustment-after-count", 5000)
	expectRecipeInventory(t, f.store, now, name, "calculated", 1000, 1000, new(int64(1000)), &count)
	later := f.count(name, 4000, time.Now())
	expectRecipeInventory(t, f.store, now, name, "confirmed", 4000, 4000, nil, &later)
	f.spend(possible, "finish-expired-variant", 1000)
	// A fully depleted variant is no longer evidence that the count overlaps a recorded expired lot.
	expectRecipeInventory(t, f.store, now, name, "confirmed", 4000, 4000, new(int64(4000)), &later)
}
