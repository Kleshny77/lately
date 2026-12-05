package fooddatacentral

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lately/internal/nutrition"
)

const (
	testAPIKey = "example_test_credential"
	testUPC    = "077034085228"
	testGTIN   = "00077034085228"
	testID     = 70001
)

func testIdentity() nutrition.ProductIdentity {
	return nutrition.ProductIdentity{
		GTIN: testGTIN, Variant: &nutrition.ProductVariant{
			Brand: "Марка Пример", Name: "Смесь Пример", PackageQuantityMilli: 510_000, PackageUnit: "g",
		},
	}
}

func testSearchPage(hits ...map[string]any) map[string]any {
	pages := 1
	if len(hits) == 0 {
		pages = 0
		hits = []map[string]any{}
	}
	return map[string]any{"totalHits": len(hits), "totalPages": pages, "currentPage": 1, "foods": hits}
}

func testSearchHit(id int, code string) map[string]any {
	return map[string]any{
		"fdcId": id, "gtinUpc": code, "dataType": "Branded", "publishedDate": "2021-10-28",
	}
}

func testDetail() map[string]any {
	return map[string]any{
		"fdcId": testID, "gtinUpc": testUPC, "dataType": "Branded", "description": " СМЕСЬ   Пример  ",
		"brandName": "Марка Пример", "brandOwner": "ООО Производитель", "packageWeight": "18 oz/510 g",
		"publicationDate": "10/28/2021", "discontinuedDate": "", "servingSize": 28, "servingSizeUnit": "g",
		"foodNutrients": []map[string]any{testNutrient(1003, "g", 14.29, "LCCS")},
		"foodUpdateLog": []map[string]any{
			{"fdcId": testID, "publicationDate": "10/28/2021"},
			{"fdcId": 70000, "publicationDate": "03/19/2021"},
		},
	}
}

func testNutrient(id int, unit string, amount any, derivation string) map[string]any {
	return map[string]any{
		"nutrient": map[string]any{"id": id, "unitName": unit},
		"amount":   amount, "foodNutrientDerivation": map[string]any{"code": derivation},
	}
}

func clientForServer(t *testing.T, handle http.HandlerFunc) *Client {
	t.Helper()
	s := httptest.NewServer(handle)
	t.Cleanup(s.Close)
	c, err := New(testAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	c.origin = s.URL
	return c
}

func writeJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("encode fixture: %v", err)
	}
}

func TestLookupUsesOnlyCurrentExactBrandedProductAndDeclaredGrams(t *testing.T) {
	detail := testDetail()
	detail["preparationStateCode"] = "UNPREPARED"
	detail["foodNutrients"] = []map[string]any{
		testNutrient(1003, "G", 14.29, "LCCS"), testNutrient(1008, "kcal", 500, "LCCS"),
		testNutrient(1004, "g", 0, "LCCS"), testNutrient(1079, "g", 2.0, "LCCS"),
		testNutrient(1079, "g", 2.001, "LCCS"), testNutrient(1089, "mg", 2.57, "LCCD"),
		testNutrient(1093, "mg", 0, "LCCD"), testNutrient(1162, "mg", 9, ""),
		testNutrient(1087, "g", 0.071, "LCCS"), testNutrient(1114, "ug", 0.0000002, "LCCS"),
		testNutrient(1092, "mg", 571, "LCCS"), testNutrient(1100, "UG", 3.45, "LCCS"),
		testNutrient(1005, "g", 42.86, "LCCS"),
	}
	detail["labelNutrients"] = map[string]any{"iron": map[string]any{"value": 0.72}}
	search := testSearchPage(testSearchHit(79999, "4006381333931"), testSearchHit(testID, testUPC))
	var requests atomic.Int32
	client := clientForServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Accept") != "application/json" {
			t.Errorf("unexpected method or request headers")
		}
		switch r.URL.Path {
		case "/fdc/v1/foods/search":
			want := url.Values{
				"api_key": {testAPIKey}, "query": {"077034085228 OR 0077034085228 OR 00077034085228"},
				"dataType": {"Branded"}, "pageNumber": {"1"}, "pageSize": {"12"},
			}
			if !reflect.DeepEqual(r.URL.Query(), want) {
				t.Error("unexpected USDA search parameters")
			}
			writeJSON(t, w, search)
		case "/fdc/v1/food/70001":
			if !reflect.DeepEqual(r.URL.Query(), url.Values{"api_key": {testAPIKey}, "format": {"full"}}) {
				t.Error("unexpected USDA detail parameters")
			}
			writeJSON(t, w, detail)
		default:
			t.Errorf("unexpected request path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	result, err := client.Lookup(t.Context(), testIdentity())
	amount := func(code string, milli int64, unit string) nutrition.ExternalNutrientCandidate {
		return nutrition.ExternalNutrientCandidate{NutrientCode: code, AmountMilli: milli, Unit: unit, BasisMilli: 100_000, BasisUnit: "g"}
	}
	want := nutrition.ExternalNutrientResult{
		Source: "usda_food_data_central", Status: "found", SourceURL: "https://fdc.nal.usda.gov/food-details/70001/nutrients",
		OfficialLabel: true,
		Nutrients: []nutrition.ExternalNutrientCandidate{
			amount("energy", 500_000, "kcal"), amount("protein", 14_290, "g"), amount("fat", 0, "g"),
			amount("potassium", 571_000, "mg"), amount("iodine", 3450, "ug"),
		},
	}
	if err != nil || !reflect.DeepEqual(result, want) || requests.Load() != 2 {
		t.Fatalf("lookup = %+v, %v (%d requests), want %+v", result, err, requests.Load(), want)
	}
	if !client.ProvidesOfficialLabel() {
		t.Fatal("the verified branded-label lookup must advertise its evidence capability")
	}
	if slices.Contains(client.SupportedNutrients(), "carbohydrate") {
		t.Fatal("USDA's total carbohydrate includes fiber and cannot fill the available carbohydrate field")
	}
}

func TestLookupRejectsAmbiguousOrUnmatchedResults(t *testing.T) {
	for _, test := range []struct {
		name, status   string
		search, detail map[string]any
		calls          int32
	}{
		{"no result", "not_found", testSearchPage(), nil, 1},
		{"fuzzy result", "not_found", testSearchPage(testSearchHit(1, "4006381333931")), nil, 1},
		{"multiple exact IDs", "identity_mismatch",
			testSearchPage(testSearchHit(testID, testUPC), testSearchHit(testID+1, testGTIN)), nil, 1},
		{"truncated results", "identity_mismatch", map[string]any{
			"totalHits": 13, "totalPages": 2, "currentPage": 1, "foods": []map[string]any{testSearchHit(testID, testUPC)},
		}, nil, 1},
		{"different detail ID", "identity_mismatch", nil, map[string]any{"fdcId": testID + 1}, 2},
		{"different detail GTIN", "identity_mismatch", nil, map[string]any{"gtinUpc": "4006381333931"}, 2},
		{"different actual brand", "identity_mismatch", nil, map[string]any{"brandName": "Другая", "brandOwner": "Марка Пример"}, 2},
		{"different description", "identity_mismatch", nil, map[string]any{"description": "Смесь Пример с ягодами"}, 2},
		{"different explicit weight", "identity_mismatch", nil, map[string]any{"packageWeight": "500 g"}, 2},
		{"no explicit metric weight", "identity_mismatch", nil, map[string]any{"packageWeight": "18 oz"}, 2},
		{"multipack", "identity_mismatch", nil, map[string]any{"packageWeight": "2 x 255 g"}, 2},
		{"conflicting dual weight", "identity_mismatch", nil, map[string]any{"packageWeight": "1 oz/510 g"}, 2},
		{"volume is not package mass", "identity_mismatch", nil, map[string]any{"packageWeight": "510 ml"}, 2},
		{"historical detail", "identity_mismatch", nil, map[string]any{"publicationDate": "9/23/2021"}, 2},
		{"superseded in history", "identity_mismatch", nil, map[string]any{
			"foodUpdateLog": []map[string]any{{"fdcId": testID + 1, "publicationDate": "10/29/2021"}},
		}, 2},
		{"ambiguous revision same date", "identity_mismatch", nil, map[string]any{
			"foodUpdateLog": []map[string]any{{"fdcId": testID + 1, "publicationDate": "10/28/2021"}},
		}, 2},
		{"discontinued", "identity_mismatch", nil, map[string]any{"discontinuedDate": "12/1/2024"}, 2},
		{"liquid serving", "no_supported_values", nil, map[string]any{"servingSizeUnit": "ml"}, 2},
		{"prepared serving", "no_supported_values", nil, map[string]any{"householdServingFullText": "1/4 cup as prepared"}, 2},
		{"explicitly prepared state", "no_supported_values", nil, map[string]any{"preparationStateCode": "PREPARED"}, 2},
		{"unspecified preparation state", "no_supported_values", nil, map[string]any{"preparationStateCode": "UNSPECIFIED"}, 2},
		{"drained state", "no_supported_values", nil, map[string]any{"preparationStateCode": "AS_DRAINED"}, 2},
		{"missing serving mass", "no_supported_values", nil, map[string]any{"servingSize": nil}, 2},
		{"serving exceeds package", "no_supported_values", nil, map[string]any{"servingSize": 511}, 2},
		{"only label numbers", "no_supported_values", nil, map[string]any{
			"foodNutrients": nil, "labelNutrients": map[string]any{"protein": map[string]any{"value": 4}},
		}, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			search := test.search
			if search == nil {
				search = testSearchPage(testSearchHit(testID, testUPC))
			}
			detail := testDetail()
			for key, value := range test.detail {
				detail[key] = value
			}
			var calls atomic.Int32
			client := clientForServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path == "/fdc/v1/foods/search" {
					writeJSON(t, w, search)
					return
				}
				writeJSON(t, w, detail)
			})
			result, err := client.Lookup(t.Context(), testIdentity())
			if err != nil || result.Status != test.status || result.OfficialLabel || len(result.Nutrients) != 0 || calls.Load() != test.calls {
				t.Fatalf("lookup = %+v, %v (%d requests), want %q and %d requests", result, err, calls.Load(), test.status, test.calls)
			}
		})
	}
}

func TestLookupProtocolFailuresAndKeyRedaction(t *testing.T) {
	for _, test := range []struct {
		name, body, retryAfter string
		status                 int
		wantTransient          bool
		wantDelay              time.Duration
	}{
		{"unauthorized", testAPIKey, "", http.StatusForbidden, false, 0},
		{"redirect", testAPIKey, "", http.StatusTemporaryRedirect, false, 0},
		{"rate limit", testAPIKey, "73", http.StatusTooManyRequests, true, 73 * time.Second},
		{"rate limit without hint", testAPIKey, "", http.StatusTooManyRequests, true, time.Hour},
		{"rate limit with malformed hint", testAPIKey, "tomorrow", http.StatusTooManyRequests, true, time.Hour},
		{"rate limit with expired hint", testAPIKey, "Sun, 06 Nov 1994 08:49:37 GMT", http.StatusTooManyRequests, true, time.Hour},
		{"rate limit hint outside scheduler range", testAPIKey, "9223372037", http.StatusTooManyRequests, false, 0},
		{"upstream timeout", testAPIKey, "", http.StatusRequestTimeout, true, 0},
		{"upstream unavailable", testAPIKey, "", http.StatusServiceUnavailable, true, 0},
		{"malformed response", testAPIKey, "", http.StatusOK, false, 0},
		{"invalid search envelope", `{"foods":[]}`, "", http.StatusOK, false, 0},
		{"oversize response", strings.Repeat("x", maxResponseSize+1), "", http.StatusOK, false, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			client := clientForServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", "/unexpected")
				if test.retryAfter != "" {
					w.Header().Set("Retry-After", test.retryAfter)
				}
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			})
			_, err := client.Lookup(t.Context(), testIdentity())
			var temporary *nutrition.TemporaryNutrientSourceError
			if transient := errors.As(err, &temporary); err == nil || transient != test.wantTransient ||
				(transient && temporary.RetryAfter != test.wantDelay) || strings.Contains(err.Error(), testAPIKey) || calls.Load() != 1 {
				t.Fatalf("lookup error = %v (%d requests), want temporary=%t Retry-After=%s", err, calls.Load(), test.wantTransient, test.wantDelay)
			}
		})
	}
	now := time.Date(2026, 11, 26, 10, 0, 0, 500_000_000, time.UTC)
	var temporary *nutrition.TemporaryNutrientSourceError
	err := responseError(http.StatusServiceUnavailable, now.Add(120*time.Second+500*time.Millisecond).Format(http.TimeFormat), now)
	if !errors.As(err, &temporary) || temporary.RetryAfter != 120*time.Second+500*time.Millisecond {
		t.Fatalf("Retry-After HTTP date yielded %v", err)
	}
}

func TestLookupCancellationAndInterruptedResponse(t *testing.T) {
	client := clientForServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "500")
		_, _ = w.Write([]byte("{"))
	})
	var temporary *nutrition.TemporaryNutrientSourceError
	if _, err := client.Lookup(t.Context(), testIdentity()); !errors.As(err, &temporary) {
		t.Fatalf("interrupted response = %v, want temporary error", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.Lookup(ctx, testIdentity()); !errors.Is(err, context.Canceled) || errors.As(err, &temporary) {
		t.Fatalf("canceled request = %v, want context cancellation", err)
	}
}

func TestLookupIncompleteIdentityDoesNotUseNetwork(t *testing.T) {
	client := clientForServer(t, func(http.ResponseWriter, *http.Request) {
		t.Error("incomplete product should not trigger any requests")
	})
	identity := testIdentity()
	identity.Variant.PackageUnit = "ml"
	for _, candidate := range []nutrition.ProductIdentity{identity, {GTIN: testGTIN}, {GTIN: "bad"}} {
		result, err := client.Lookup(t.Context(), candidate)
		if err != nil || result.Status != "identity_mismatch" {
			t.Fatalf("lookup = %v, %v", result, err)
		}
	}
	for _, key := range []string{"", "with spaces", "has\nnewline", "would&split"} {
		if _, err := New(key); err == nil || (key != "" && strings.Contains(err.Error(), key)) {
			t.Fatal("invalid key accepted or leaked")
		}
	}
}
