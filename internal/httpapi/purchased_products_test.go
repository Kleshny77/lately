package httpapi

import (
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"lately/internal/nutrition"
	"lately/internal/packagelabel"
)

const purchasedProductsPath = "/v1/products/from-purchases"

func TestPurchasedProductResolution(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	past := time.Date(2020, 2, 3, 9, 0, 0, 0, time.UTC)
	future := time.Date(9999, 2, 3, 9, 0, 0, 0, time.UTC)

	createProduct := func(account, name string, identity *nutrition.ProductIdentity) nutrition.Product {
		t.Helper()
		product, err := store.CreateProductCard(t.Context(), account, nutrition.CreateProduct{Name: name, Identity: identity})
		if err != nil {
			t.Fatal(err)
		}
		return product
	}
	saveReceipt := func(account, number string, boughtAt time.Time, name string, identity *nutrition.ProductIdentity) {
		t.Helper()
		receipt, _, err := store.CreateReceipt(t.Context(), account, nutrition.CreateReceipt{
			FiscalIdentity: nutrition.FiscalReceiptIdentity{FN: "1", FD: number, FP: "2"},
			PurchasedAt:    boughtAt,
			Items:          []nutrition.ReceiptItem{{Name: name, QuantityMilli: 1000, QuantityUnit: "piece", Identity: identity}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if identity != nil && receipt.Items[0].ProductID == nil {
			t.Fatalf("missing receipt link for %q", name)
		}
	}
	resolve := func(query string) nutrition.PurchasedProductResolution {
		t.Helper()
		response := request(handler, http.MethodGet, purchasedProductsPath+"?q="+url.QueryEscape(query), "", "")
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected cache policy: %v", response.Header())
		}
		return decode[nutrition.PurchasedProductResolution](t, response, http.StatusOK)
	}

	gtin := &nutrition.ProductIdentity{GTIN: "036000291452"}
	product := createProduct(owner, "Белые сладости", gtin)
	purchasedVariant := &nutrition.ProductVariant{Brand: "Берёза", Name: "Зефир яблочный", PackageQuantityMilli: 200_000, PackageUnit: "g"}
	if _, err := store.RecordPackageReading(t.Context(), owner, "verified-test-package", product.ID, nutrition.PackageReadingInput{
		PackageRevision: "Тестовая этикетка", Identity: nutrition.ProductIdentity{GTIN: gtin.GTIN, Variant: purchasedVariant},
		Panels: []packagelabel.Panel{{Side: "front", SourceURL: "https://example.test/label", Text: "Зефир яблочный 200 г"}},
	}); err != nil {
		t.Fatal(err)
	}
	saveReceipt(owner, "1", past, "Зефир старая этикетка 300 г", gtin)
	saveReceipt(owner, "2", past.Add(time.Hour), "ЗЕФИР ЯБЛОЧНЫЙ", &nutrition.ProductIdentity{GTIN: gtin.GTIN, Variant: purchasedVariant})
	saveReceipt(owner, "3", past, "Зефир без связи", nil)

	createProduct(owner, "Зефир каталога", nil)
	futureCard := createProduct(owner, "Зефир будущего", &nutrition.ProductIdentity{GTIN: "96385074"})
	saveReceipt(owner, "4", future, futureCard.Name, futureCard.Identity)
	otherCard := createProduct("other-account", "Чужой зефир", gtin)
	saveReceipt("other-account", "1", past, otherCard.Name, gtin)

	expectStatus(t, request(handler, http.MethodPost, "/v1/meals", "before-purchased-product-search", create), http.StatusCreated)
	before := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK)

	for _, query := range []string{"МОЙ ОБЫЧНЫЙ ЗЕФИР", "береза", "БЕЛЫЕ СЛАДОСТИ"} {
		result := resolve(query)
		want := []nutrition.PurchasedProductCandidate{{
			Product: product, ReceiptName: "ЗЕФИР ЯБЛОЧНЫЙ", ReceiptVariant: purchasedVariant,
		}}
		if result.Status != "matched" || result.ProductID != product.ID || result.Question != "" ||
			result.HasMore || !reflect.DeepEqual(result.Candidates, want) {
			t.Fatalf("%q: %+v; want one card with receipt evidence %+v", query, result, want)
		}
	}
	for _, query := range []string{"зеф", "зефир без связи", "зефир каталога", "зефир будущего", "чужой зефир"} {
		result := resolve(query)
		if result.Status != "no_match" || result.Candidates == nil || len(result.Candidates) != 0 ||
			result.ProductID != "" || result.Question != "" || result.HasMore {
			t.Fatalf("%q: %+v; want no matches", query, result)
		}
	}

	largerVariant := &nutrition.ProductVariant{Brand: "Берёза", Name: "Зефир яблочный", PackageQuantityMilli: 300_000, PackageUnit: "g"}
	larger := createProduct(owner, "Зефир в большой пачке", &nutrition.ProductIdentity{Variant: largerVariant, GTIN: "4006381333931"})
	saveReceipt(owner, "5", past.Add(24*time.Hour), "Зефир в большой пачке", &nutrition.ProductIdentity{GTIN: larger.Identity.GTIN})
	for _, query := range []string{"зефир", "зефир?"} {
		result := resolve(query)
		if result.Status != "ambiguous" || result.ProductID != "" || result.Question != "Какой вариант записать?" ||
			result.HasMore || len(result.Candidates) != 2 || result.Candidates[0].Product.ID != product.ID ||
			!reflect.DeepEqual(result.Candidates[1].Product, larger) || result.Candidates[1].ReceiptVariant != nil {
			t.Fatalf("%q: %+v; want both cards and a question", query, result)
		}
	}

	drinkVariant := &nutrition.ProductVariant{Brand: "Роса", Name: "Напиток", PackageQuantityMilli: 250_500, PackageUnit: "ml"}
	drink := createProduct(owner, drinkVariant.Name, &nutrition.ProductIdentity{Variant: drinkVariant})
	saveReceipt(owner, "50", past, drink.Name, drink.Identity)
	waffleVariant := &nutrition.ProductVariant{Brand: "Ива", Name: "Вафли", PackageQuantityMilli: 6_000, PackageUnit: "piece"}
	waffles := createProduct(owner, waffleVariant.Name, &nutrition.ProductIdentity{Variant: waffleVariant})
	saveReceipt(owner, "51", past, waffles.Name, waffles.Identity)
	for _, tc := range []struct{ query, productID string }{
		{"мой обычный зефир\u00a0200г", product.ID},
		{"зефир 300 г", larger.ID},
		{"зефир 0.3kg", larger.ID},
		{"зефир 0,2 кг?", product.ID},
		{"зефир 300 г?", larger.ID},
		{"зефир 200 г!", product.ID},
		{"НАПИТОК 250,5 МЛ", drink.ID},
		{"НАПИТОК 250,5 МЛ ?", drink.ID},
		{"вафли 6 шт.", waffles.ID},
		{"вафли 6 шт.?", waffles.ID},
	} {
		result := resolve(tc.query)
		if result.Status != "matched" || result.ProductID != tc.productID || len(result.Candidates) != 1 {
			t.Fatalf("%q: %+v; want exact confirmed size for %s", tc.query, result, tc.productID)
		}
	}
	for _, query := range []string{
		"зефир 250 г?", "зефир 0,25 кг?", "зефир 0,2 л", "зефир 200 мл", "напиток 250,501 мл", "старая этикетка 200 г", "старая этикетка 300 г", "старая этикетка 300 г?",
	} {
		if result := resolve(query); result.Status != "no_match" || len(result.Candidates) != 0 {
			t.Fatalf("%q: %+v; want no match without compatible size evidence", query, result)
		}
	}
	for _, query := range []string{"зефир -300 г?", "зефир 10,0001 г!", "зефир -0,3 кг", "зефир 0.0000001 kg", "зефир 9223372036854.775808 кг"} {
		response := request(handler, http.MethodGet, purchasedProductsPath+"?q="+url.QueryEscape(query), "", "")
		if result := decode[apiError](t, response, http.StatusBadRequest); result.Code != "invalid_request" || result.Field != "q" {
			t.Fatalf("invalid search %q: %+v", query, result)
		}
	}

	for i := 0; i < 4; i++ {
		suffix := strconv.Itoa(i)
		variant := &nutrition.ProductVariant{Brand: "Берёза", Name: "Зефир " + suffix, PackageQuantityMilli: 200_000, PackageUnit: "g"}
		card := createProduct(owner, variant.Name, &nutrition.ProductIdentity{Variant: variant})
		saveReceipt(owner, "6"+suffix, past, card.Name, card.Identity)
	}
	limited := resolve("зефир")
	if limited.Status != "ambiguous" || limited.ProductID != "" || !limited.HasMore || len(limited.Candidates) != 5 {
		t.Fatalf("capped candidates: %+v; want five cards and has_more", limited)
	}
	if after := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK); !reflect.DeepEqual(after, before) {
		t.Fatalf("search or adding receipts changed day totals: before %+v, after %+v", before, after)
	}
}

func TestPurchasedProductAuthorizationAndValidation(t *testing.T) {
	handler := NewHandler(nil, testSessions{account: owner})
	expectStatus(t, requestWithToken(handler, "", http.MethodGet, purchasedProductsPath+"?q=food", "", ""), http.StatusUnauthorized)
	for _, query := range []string{
		"", "?q=", "?q=+%21", "?q=%00", "?q=%FF", "?q=food&q=other",
		"?q=" + url.QueryEscape("мой обычный"),
		"?q=" + url.QueryEscape("300 г"),
		"?q=" + url.QueryEscape("зефир -300 г"),
		"?q=" + url.QueryEscape("зефир 10,0001 г"),
		"?q=" + url.QueryEscape("зефир 9223372036854776 г"),
		"?q=" + strings.Repeat("x", 161),
	} {
		result := decode[apiError](t, request(handler, http.MethodGet, purchasedProductsPath+query, "", ""), http.StatusBadRequest)
		if result.Code != "invalid_request" || result.Field != "q" {
			t.Fatalf("invalid search %q: %+v", query, result)
		}
	}
}
