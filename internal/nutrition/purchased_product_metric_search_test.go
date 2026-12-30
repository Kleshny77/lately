package nutrition

import (
	"errors"
	"math"
	"reflect"
	"testing"
)

func TestPurchasedProductQueryMetricPackages(t *testing.T) {
	for _, tc := range []struct {
		query string
		unit  string
		milli int64
	}{
		{"товар 0,45 л?", "ml", 450000},
		{"товар 0.45L", "ml", 450000},
		{"товар 0.3kg", "g", 300000},
		{"товар 1,250 КГ!", "g", 1250000},
		{"товар 0,2505000 л.", "ml", 250500},
		{"товар 0.000001 кг", "g", 1},
		{"товар 9223372036854.775807 kg", "g", math.MaxInt64},
		{"товар 300 г", "g", 300000},
		{"товар 250,5 мл", "ml", 250500},
		{"товар 6 шт.", "piece", 6000},
	} {
		t.Run(tc.query, func(t *testing.T) {
			got, err := parsePurchasedProductQuery(tc.query)
			want := purchasedProductQuery{terms: []string{"товар"}, packageUnit: tc.unit, packageQuantityMilli: tc.milli}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v (%v), want %+v", got, err, want)
			}
		})
	}
	for _, invalid := range []string{
		"товар 0 кг", "товар -0,45л", "товар 0.0000001 kg", "товар 9223372036854.775808 l",
		"товар 9223372036855 kg", "товар 0.0001 g", "товар 0.0001 ml", "0.3kg",
		"энергос 2 × 450 мл", "энергос 2 х 450 мл", "энергос 2 x 450 мл",
		"энергос 2×450 мл", "энергос 2Х0,45 л", "энергос 2X450ml",
		"энергос 2 * 450 мл", "энергос 2*450 мл",
	} {
		t.Run(invalid, func(t *testing.T) {
			if _, err := parsePurchasedProductQuery(invalid); !errors.Is(err, ErrInvalidPurchasedProductQuery) {
				t.Fatalf("expected invalid query, got %v", err)
			}
		})
	}
	got, err := parsePurchasedProductQuery("товар 2x4 450 мл")
	want := purchasedProductQuery{terms: []string{"товар", "2x4"}, packageUnit: "ml", packageQuantityMilli: 450000}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("numeric model with independent size: got %+v (%v), want %+v", got, err, want)
	}
}

func TestStockCountNameMetricPackagesKeepLiteralMeaning(t *testing.T) {
	for _, tc := range []struct {
		name  string
		terms []string
	}{
		{"товар 0,45 л?", []string{"товар", "0", "45", "л"}},
		{"товар 0.3kg", []string{"товар", "0", "3kg"}},
		{"товар 1 кг", []string{"товар", "1", "кг"}},
		{"товар 300 г?", []string{"товар", "300", "г"}},
	} {
		got, err := parseStockCountName(tc.name)
		want := purchasedProductQuery{terms: tc.terms}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %+v (%v), want %+v", tc.name, got, err, want)
		}
	}
	got, err := parseStockCountName("товар 300 г")
	want := purchasedProductQuery{terms: []string{"товар"}, packageUnit: "g", packageQuantityMilli: 300000}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("existing gram syntax changed: got %+v (%v), want %+v", got, err, want)
	}
}
