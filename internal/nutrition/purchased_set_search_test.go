package nutrition

import (
	"errors"
	"testing"
)

func TestPurchasedHistoryExplicitSetQuery(t *testing.T) {
	for _, query := range []string{
		"набор энергетик 2 × 450 мл", "энергетик набор 2х0,45л?", "набор энергетик 2X450ml", "набор энергетик 2*0.45 L",
	} {
		got, err := parsePurchasedHistoryQuery(query)
		if err != nil || got.setCount != 2 || got.setSingleMilli != 450000 ||
			got.packageQuantityMilli != 900000 || got.packageUnit != "ml" {
			t.Fatalf("%q: %+v, %v", query, got, err)
		}
		if _, err := parsePurchasedProductQuery(query); !errors.Is(err, ErrInvalidPurchasedProductQuery) {
			t.Fatalf("current-stock parser accepted %q: %v", query, err)
		}
	}
	for _, query := range []string{
		"энергетик 2 × 450 мл", "набор 2 × 450 мл", "набор товар 1 × 450 мл",
		"набор товар 0 × 450 мл", "набор товар -2 × 450 мл", "набор товар 2,5 × 450 мл",
		"набор товар 2 × 0 мл", "набор товар 2 × -450 мл", "набор товар 2 × 0.0000001 л",
		"набор товар 9223372036854775808 × 450 мл", "набор товар 2 × 9223372036854.775807 кг",
		"набор товар 2 × 3 × 150 мл", "набор товар 2 × 450 шт",
	} {
		if _, err := parsePurchasedHistoryQuery(query); !errors.Is(err, ErrInvalidPurchasedProductQuery) {
			t.Errorf("accepted invalid %q: %v", query, err)
		}
	}
	plain, err := parsePurchasedHistoryQuery("набор 2 хлеба")
	if err != nil || plain.setCount != 0 {
		t.Fatalf("ordinary receipt query: %+v, %v", plain, err)
	}
	mass, err := parsePurchasedHistoryQuery("набор товар 2 × 0.3 кг")
	if err != nil || mass.packageUnit != "g" || mass.packageQuantityMilli != 600000 {
		t.Fatalf("mass: %+v, %v", mass, err)
	}
}

func TestPurchasedHistoryExplicitSetEvidence(t *testing.T) {
	q, err := parsePurchasedHistoryQuery("энергетик набор зеро 2 × 450 мл")
	if err != nil {
		t.Fatal(err)
	}
	variant := &ProductVariant{Name: "Энергетик ягода зеро", Brand: "Тест", PackageQuantityMilli: 900000, PackageUnit: "ml"}
	identity := &ProductIdentity{Variant: variant}
	for _, test := range []struct {
		name, unit string
		receipt    *ProductIdentity
		want       bool
	}{
		{"Энергетик набор ягода Zero 2 × 0,45 л", "piece", identity, true},
		{"Энергетик ягода Zero набор 2х450мл", "piece", identity, true},
		{"Энергетик ягода Zero 2 × 450 мл", "piece", identity, false},
		{"Энергетик набор ягода Zero 900 мл", "piece", identity, false},
		{"Энергетик набор ягода Zero 3 × 300 мл", "piece", identity, false},
		{"Энергетик набор ягода Zero 2 × 450 мл", "ml", identity, false},
		{"Энергетик набор ягода Zero 2 × 450 мл", "piece", nil, false},
		{"Энергетик набор ягода 2 × 450 мл", "piece", identity, false},
		{"Йогурт набор ягода Zero 2 × 450 мл", "piece", identity, false},
		{"Энергетик набор ягода Caffeine Zero 2 × 450 мл", "piece", identity, false},
		{"Энергетик набор ягода Zero 2 × 3 × 150 мл", "piece", identity, false},
		{"Энергетик набор ягода Zero 2 × 449 мл", "piece", identity, false},
	} {
		evidence := stockProductEvidence{product: Product{ID: "test-card", CreateProduct: CreateProduct{Name: "Энергетик ягода зеро", Identity: identity}}, lotName: test.name, receiptIdentity: test.receipt}
		if got := q.matches(evidence, test.unit); got != test.want {
			t.Errorf("%q (%q): got %t, want %t", test.name, test.unit, got, test.want)
		}
	}
}

func TestPurchasedHistoryExplicitSetRejectsUnsupportedZeroEvidence(t *testing.T) {
	q, err := parsePurchasedHistoryQuery("набор энергетик зеро 2 × 450 мл")
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		name, brand, variant, cardName string
	}{
		{"Набор энергетик Zero 2×450 мл", "Zero", "Ягода", "Энергетик Ягода"},
		{"Набор энергетик Zero Sugar 2×450 мл", "Zero Sugar", "Ягода", "Энергетик Ягода"},
		{"Набор энергетик Zero 2×450 мл", "Марка", "Ягода Caffeine Zero", "Энергетик Ягода"},
		{"Набор энергетик Zero 2×450 мл", "Марка", "Ягода", "Энергетик Caffeine Zero"},
	} {
		identity := &ProductIdentity{Variant: &ProductVariant{
			Name: spec.variant, Brand: spec.brand, PackageQuantityMilli: 900000, PackageUnit: "ml",
		}}
		row := stockProductEvidence{product: Product{ID: "test-card", CreateProduct: CreateProduct{Name: spec.cardName, Identity: identity}}, lotName: spec.name, receiptIdentity: identity}
		if q.matches(row, "piece") {
			t.Errorf("unsupported shorthand matched: %+v", spec)
		}
	}
}

func TestPurchasedHistoryExplicitSetRejectsConflictingCard(t *testing.T) {
	q, err := parsePurchasedHistoryQuery("набор энергетик 2 × 450 мл")
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		name, variant string
	}{
		{"Энергетик ягода с сахаром", "Ягода с сахаром"},
		{"Йогурт ягода Zero", "Ягода Zero"},
	} {
		identity := &ProductIdentity{Variant: &ProductVariant{
			Name: spec.variant, Brand: "Марка", PackageQuantityMilli: 900000, PackageUnit: "ml",
		}}
		row := stockProductEvidence{
			product: Product{ID: "test-card", CreateProduct: CreateProduct{Name: spec.name, Identity: identity}},
			lotName: "Энергетик набор ягода Zero 2×450 мл", receiptIdentity: identity,
		}
		if q.matches(row, "piece") {
			t.Errorf("conflicting card matched: %+v", spec)
		}
	}
}
