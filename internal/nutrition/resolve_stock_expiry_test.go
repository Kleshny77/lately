package nutrition

import (
	"slices"
	"testing"
	"time"
)

func TestResolveStockExpiryUsesLocalDayForIndividualLots(t *testing.T) {
	fixture := openInventoryFixture(t)
	ctx := t.Context()
	location, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		t.Fatal(err)
	}
	store := NewStoreWithStockLocation(fixture.pool, location)
	const name = "Йогурт Север"
	product, err := store.CreateProductCard(ctx, inventoryOwner, CreateProduct{
		Name: name,
		Identity: &ProductIdentity{Variant: &ProductVariant{
			Brand: "Север", Name: "Йогурт", PackageQuantityMilli: 180_000, PackageUnit: "g",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	purchasedAt := time.Now().Add(-time.Hour)
	lots := map[string]string{}
	for _, spec := range []struct {
		key  string
		date *string
	}{
		{"yesterday", new("2026-02-28")},
		{"today", new("2026-03-01")},
		{"tomorrow", new("2026-03-02")},
		{"unknown", nil},
	} {
		lot, created, err := store.ReceiveManualStockLot(ctx, inventoryOwner, spec.key, CreateManualStockLot{
			ProductID: product.ID, PurchasedAt: purchasedAt, QuantityMilli: 1000, QuantityUnit: "piece",
		})
		if err != nil || !created {
			t.Fatalf("lot fixture: %+v, %v", lot, err)
		}
		lots[spec.key] = lot.ID
		if spec.date != nil {
			if _, err := store.SetStockLotExpiry(ctx, inventoryOwner, lot.ID, SetStockLotExpiry{ExpiresOn: spec.date}); err != nil {
				t.Fatal(err)
			}
		}
	}
	resolve := func(at time.Time, localDay string) CurrentStockResolution {
		t.Helper()
		result, err := store.resolveCurrentStock(ctx, inventoryOwner, name, false, at)
		if err != nil || result.Status != "matched" || result.ExpiryAsOf != localDay ||
			len(result.Candidates) != 1 || result.Candidates[0].ProductID != product.ID {
			t.Fatalf("one available product on %s: %+v, %v", localDay, result, err)
		}
		return result
	}
	checkCandidate := func(result CurrentStockResolution, key, status string, dated bool) {
		t.Helper()
		if !slices.ContainsFunc(result.Candidates[0].Lots, func(lot CurrentStockLot) bool {
			return lot.LotID == lots[key] && lot.ExpiryStatus == status && (lot.ExpiresOn != nil) == dated
		}) {
			t.Fatalf("missing candidate %s with %s in %+v", key, status, result.Candidates)
		}
	}
	checkExpired := func(result CurrentStockResolution, key string) {
		t.Helper()
		if slices.ContainsFunc(result.Candidates[0].Lots, func(lot CurrentStockLot) bool { return lot.LotID == lots[key] }) ||
			!slices.ContainsFunc(result.ExpiryChecks, func(item CurrentStockExpiryCheck) bool {
				return item.LotID == lots[key] && item.ProductID == product.ID &&
					item.ExpiryStatus == "expired" && item.QuantityMilli == "1000" && item.ExpiresOn != nil
			}) {
			t.Fatalf("expired lot %s should only require expiry review: %+v", key, result)
		}
	}
	boundary := time.Date(2026, 3, 1, 21, 0, 0, 0, time.UTC)
	before := resolve(boundary.Add(-time.Nanosecond), "2026-03-01")
	checkExpired(before, "yesterday")
	checkCandidate(before, "today", "today", true)
	checkCandidate(before, "tomorrow", "future", true)
	checkCandidate(before, "unknown", "unknown", false)

	after := resolve(boundary, "2026-03-02")
	checkExpired(after, "today")
	checkCandidate(after, "tomorrow", "today", true)
	checkCandidate(after, "unknown", "unknown", false)
	if len(after.ExpiryChecks) != 2 || len(after.Candidates[0].Lots) != 2 {
		t.Fatalf("unexpected lots at local midnight: %+v", after)
	}
}
