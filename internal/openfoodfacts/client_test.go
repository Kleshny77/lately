package openfoodfacts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"lately/internal/nutrition"
)

const fixtureUserAgent = "Lately/0.1 (engineering@example.test)"
const fixtureGTIN = "04006381333931"
const fixtureReturnedCode = "4006381333931"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func fakeClient(t *testing.T, perform roundTripFunc) *Client {
	t.Helper()
	client, err := New(fixtureUserAgent)
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = perform
	client.gate = newRequestGate(0)
	return client
}

func fakeHTTPResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func fixtureIdentity() nutrition.ProductIdentity {
	return nutrition.ProductIdentity{GTIN: fixtureGTIN, Variant: &nutrition.ProductVariant{
		Brand: "Марка Пример", Name: "Тестовая Смесь", PackageQuantityMilli: 500_000, PackageUnit: "g",
	}}
}

func fixtureProduct() map[string]any {
	return map[string]any{
		"code": fixtureReturnedCode, "brands": "  марка  ПРИМЕР ", "product_name": " тестовая\u00a0смесь ",
		"quantity": "0,5 кг", "product_quantity": "500", "product_quantity_unit": "g",
		"nutrition": inputSets(labelInputSet(map[string]any{"proteins": point(4.235, "g")})),
	}
}

func inputSets(sets ...map[string]any) map[string]any {
	return map[string]any{"input_sets": sets}
}

func labelInputSet(values map[string]any) map[string]any {
	return map[string]any{"preparation": "as_sold", "per": "100g", "per_quantity": 100, "per_unit": "g",
		"source": "packaging", "nutrients": values}
}

func point(value any, unit string) map[string]any {
	return map[string]any{"value": value, "unit": unit}
}

func productJSON(t *testing.T, code string, product map[string]any) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"code": code, "status": "success", "result": map[string]any{"id": "product_found"}, "product": product})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestLookupMatchesIdentityAndConvertsDeclaredUnits(t *testing.T) {
	product := fixtureProduct()
	product["product_quantity"] = 500.0
	product["nutrition"] = inputSets(labelInputSet(map[string]any{
		"energy-kcal": point(198.5, "kcal"), "energy-kj": point(831, "kJ"), "proteins": point("4235", "mg"),
		"carbohydrates": point(0.01275, "kg"), "sugars": point(0, "g"), "iron": point(4.5, "mg"),
		"iodine": point(125, "µg"), "vitamin-b12": point(1.2e-7, "g"),
		"fat":   map[string]any{"value": 0, "unit": "g", "modifier": "<"},
		"fiber": point(0.00008, "g"), "vitamin-d": point(1e-12, "g"),
		"salt":   map[string]any{"value": 0.1, "unit": "g", "value_string": "<0.1"},
		"sodium": point(0.001, "% dv"), "calcium": point(-7, "mg"), "potassium": point(nil, "mg"),
		"magnesium": map[string]any{"value_computed": 42, "unit": "mg"}, "saturated-fat": point(1.6, ""),
	}))
	body := productJSON(t, fixtureReturnedCode, product)
	requests := 0
	client := fakeClient(t, func(req *http.Request) (*http.Response, error) {
		requests++
		if req.Method != http.MethodGet || req.URL.Scheme != "https" || req.URL.Host != "world.openfoodfacts.org" ||
			req.URL.Path != "/api/v3.6/product/"+fixtureGTIN+".json" || req.URL.User != nil || req.Body != nil ||
			req.Header.Get("User-Agent") != fixtureUserAgent || req.Header.Get("Accept") != "application/json" || req.Header.Get("Authorization") != "" {
			t.Errorf("unexpected Open Food Facts request: %s %s, %v", req.Method, req.URL, req.Header)
		}
		if query := req.URL.Query(); len(query) != 1 || !reflect.DeepEqual(query["fields"], []string{
			"code,product_name,brands,quantity,product_quantity,product_quantity_unit,nutrition",
		}) {
			t.Errorf("unexpected request query: %v", query)
		}
		return fakeHTTPResponse(http.StatusOK, body), nil
	})
	result, err := client.Lookup(t.Context(), fixtureIdentity())
	wanted := nutrition.ExternalNutrientResult{
		Source: "open_food_facts", Status: "found", SourceURL: sourceOrigin + "/product/" + fixtureReturnedCode,
		Nutrients: []nutrition.ExternalNutrientCandidate{
			nutrient("energy", "kcal", 198500),
			nutrient("protein", "g", 4235),
			nutrient("carbohydrate", "g", 12750),
			nutrient("sugar", "g", 0),
			nutrient("iron", "mg", 4500),
			nutrient("iodine", "ug", 125000),
			nutrient("vitamin_b12", "ug", 120),
		},
	}
	if err != nil || requests != 1 || !reflect.DeepEqual(result, wanted) {
		t.Fatalf("lookup = %+v, %v after %d requests\nwant %+v", result, err, requests, wanted)
	}
	codes := client.SupportedNutrients()
	seen := make(map[string]bool)
	for _, code := range codes {
		if seen[code] {
			t.Fatalf("duplicate supported code %q", code)
		}
		seen[code] = true
	}
	for _, item := range wanted.Nutrients {
		if !slices.Contains(codes, item.NutrientCode) {
			t.Fatalf("extracted unsupported nutrient %q", item.NutrientCode)
		}
	}
}

func TestLookupRejectsPackageMismatchOrMissingNutrition(t *testing.T) {
	for _, test := range []struct {
		name   string
		change map[string]any
		code   string
		status string
	}{
		{"different nested GTIN", map[string]any{"code": "5901234123457"}, fixtureReturnedCode, "identity_mismatch"},
		{"malformed nested GTIN", map[string]any{"code": "4006381333930"}, fixtureReturnedCode, "identity_mismatch"},
		{"different envelope GTIN", nil, "5901234123457", "identity_mismatch"},
		{"brand is not a substring match", map[string]any{"brands": "Марка Пример, Чужая марка"}, fixtureReturnedCode, "identity_mismatch"},
		{"name is not a substring match", map[string]any{"product_name": "Тестовая Смесь без сахара"}, fixtureReturnedCode, "identity_mismatch"},
		{"wrong printed mass", map[string]any{"quantity": "450 g"}, fixtureReturnedCode, "identity_mismatch"},
		{"wrong derived mass", map[string]any{"product_quantity": "500.001"}, fixtureReturnedCode, "identity_mismatch"},
		{"missing normalized unit", map[string]any{"product_quantity_unit": ""}, fixtureReturnedCode, "identity_mismatch"},
		{"liquid", map[string]any{"quantity": "500 ml", "product_quantity_unit": "ml"}, fixtureReturnedCode, "identity_mismatch"},
		{"multipack", map[string]any{"quantity": "2 × 250 g"}, fixtureReturnedCode, "identity_mismatch"},
		{"multiple marks", map[string]any{"quantity": "500 g + 20 g"}, fixtureReturnedCode, "identity_mismatch"},
		{"unknown derived quantity", map[string]any{"product_quantity": nil}, fixtureReturnedCode, "identity_mismatch"},
		{"derived quantity type", map[string]any{"product_quantity": true}, fixtureReturnedCode, "identity_mismatch"},
		{"only old ambiguous basis", map[string]any{"nutrition": nil, "nutrition_data_per": "100g",
			"nutriments": map[string]any{"proteins_100g": 4.235}}, fixtureReturnedCode, "no_supported_values"},
	} {
		t.Run(test.name, func(t *testing.T) {
			product := fixtureProduct()
			for key, value := range test.change {
				product[key] = value
			}
			body := productJSON(t, test.code, product)
			client := fakeClient(t, func(*http.Request) (*http.Response, error) {
				return fakeHTTPResponse(http.StatusOK, body), nil
			})
			result, err := client.Lookup(t.Context(), fixtureIdentity())
			if err != nil || result.Status != test.status || len(result.Nutrients) != 0 {
				t.Fatalf("got %+v, %v, want %s without values", result, err, test.status)
			}
		})
	}
}

func TestLookupRequiresAnExplicitAsSoldBasisInGrams(t *testing.T) {
	for _, test := range []struct {
		name    string
		changes map[string]any
	}{
		{"per 100 milliliters", map[string]any{"per": "100ml", "per_unit": "ml"}},
		{"per serving", map[string]any{"per": "serving"}},
		{"per kilogram", map[string]any{"per": "1kg", "per_quantity": 1, "per_unit": "kg"}},
		{"prepared", map[string]any{"preparation": "prepared"}},
		{"missing preparation", map[string]any{"preparation": nil}},
		{"missing basis", map[string]any{"per": nil}},
		{"derived source", map[string]any{"source": "estimate"}},
		{"missing source", map[string]any{"source": nil}},
		{"conflicting declared unit", map[string]any{"per_unit": "ml"}},
		{"conflicting declared quantity", map[string]any{"per_quantity": 35}},
	} {
		t.Run(test.name, func(t *testing.T) {
			set := labelInputSet(map[string]any{"proteins": point(6, "g")})
			for key, value := range test.changes {
				set[key] = value
			}
			product := fixtureProduct()
			product["nutrition"] = inputSets(set)
			body := productJSON(t, fixtureReturnedCode, product)
			client := fakeClient(t, func(*http.Request) (*http.Response, error) {
				return fakeHTTPResponse(http.StatusOK, body), nil
			})
			result, err := client.Lookup(t.Context(), fixtureIdentity())
			if err != nil || result.Status != "no_supported_values" || len(result.Nutrients) != 0 {
				t.Fatalf("got %+v, %v, want no_supported_values", result, err)
			}
		})
	}
}

func TestLookupKeepsOnlyAgreedValuesWithMatchingBasis(t *testing.T) {
	packaging := labelInputSet(map[string]any{
		"proteins": point(4, "g"), "sugars": point(0, "g"), "fiber": point(2, "g"),
		"energy-kcal": point(100, "kcal"), "energy-kj": point(418, "kJ"),
		"iron": map[string]any{"value": 1.2, "value_string": "1,2", "unit": "mg"},
	})
	manufacturer := labelInputSet(map[string]any{
		"proteins": point(4000, "mg"), "sugars": point(1, "g"), "fiber": point(2.000001, "g"),
		"energy-kcal": point(120, "kcal"), "energy-kj": point(418, "kJ"), "vitamin-c": point(5, "mg"),
	})
	manufacturer["source"] = "manufacturer"
	delete(manufacturer, "per_quantity")
	delete(manufacturer, "per_unit")
	milliliters := labelInputSet(map[string]any{"proteins": point(14, "g"), "iron": point(9, "mg")})
	milliliters["per"], milliliters["per_unit"] = "100ml", "ml"
	prepared := labelInputSet(map[string]any{"vitamin-c": point(99, "mg")})
	prepared["preparation"] = "prepared"
	product := fixtureProduct()
	product["nutrition"] = inputSets(milliliters, packaging, manufacturer, prepared)
	body := productJSON(t, fixtureReturnedCode, product)
	client := fakeClient(t, func(*http.Request) (*http.Response, error) {
		return fakeHTTPResponse(http.StatusOK, body), nil
	})
	result, err := client.Lookup(t.Context(), fixtureIdentity())
	want := []nutrition.ExternalNutrientCandidate{
		nutrient("protein", "g", 4000), nutrient("iron", "mg", 1200), nutrient("vitamin_c", "mg", 5000),
	}
	if err != nil || result.Status != "found" || !reflect.DeepEqual(result.Nutrients, want) {
		t.Fatalf("got %+v, %v, want %+v", result, err, want)
	}
}

func TestLookupWithNoNutritionOnPackagingCanUseManufacturer(t *testing.T) {
	packaging := labelInputSet(map[string]any{"proteins": point(4, "g")})
	manufacturer := labelInputSet(map[string]any{"energy-kj": point(590, "kJ")})
	manufacturer["source"] = "manufacturer"
	data := inputSets(packaging, manufacturer)
	data["no_nutrition_data_on_packaging"] = true
	product := fixtureProduct()
	product["nutrition"] = data
	body := strings.Replace(productJSON(t, fixtureReturnedCode, product), `"status":"success"`, `"status":"success_with_warnings"`, 1)
	client := fakeClient(t, func(*http.Request) (*http.Response, error) {
		return fakeHTTPResponse(http.StatusOK, body), nil
	})
	result, err := client.Lookup(t.Context(), fixtureIdentity())
	want := []nutrition.ExternalNutrientCandidate{nutrient("energy", "kj", 590000)}
	if err != nil || result.Status != "found" || !reflect.DeepEqual(result.Nutrients, want) {
		t.Fatalf("got %+v, %v, want %+v", result, err, want)
	}
}

func TestLookupSkipsIncompleteLocalIdentityWithoutRequest(t *testing.T) {
	client := fakeClient(t, func(*http.Request) (*http.Response, error) {
		t.Error("local identity did not pass, but request was sent")
		return nil, errors.New("unexpected request")
	})
	for _, identity := range []nutrition.ProductIdentity{
		{}, {GTIN: fixtureGTIN}, {GTIN: "../../unsafe", Variant: fixtureIdentity().Variant},
		{GTIN: fixtureGTIN, Variant: &nutrition.ProductVariant{Brand: "Example", Name: "Milk", PackageUnit: "ml", PackageQuantityMilli: 500000}},
	} {
		result, err := client.Lookup(t.Context(), identity)
		if err != nil || result.Status != "identity_mismatch" {
			t.Fatalf("incomplete identity = %+v %v", result, err)
		}
	}
}

func TestLookupHandlesProtocolFailures(t *testing.T) {
	for _, test := range []struct {
		name, body string
		code       int
		wantStatus string
	}{
		{"HTTP 404", "", http.StatusNotFound, "not_found"},
		{"HTTP 404 with v3 envelope", `{"status":"failure","result":{"id":"product_not_found"}}`, http.StatusNotFound, "not_found"},
		{"too many requests", "provider details", http.StatusTooManyRequests, ""},
		{"provider unavailable", "provider details", http.StatusServiceUnavailable, ""},
		{"malformed", `{"status":`, http.StatusOK, ""},
		{"missing status", `{"code":"4006381333931"}`, http.StatusOK, ""},
		{"old integer status", `{"status":1,"code":"4006381333931"}`, http.StatusOK, ""},
		{"failed envelope", `{"status":"failure","product":{}}`, http.StatusOK, ""},
		{"partial envelope with errors", `{"status":"success_with_errors","product":{}}`, http.StatusOK, ""},
		{"missing product", `{"status":"success"}`, http.StatusOK, ""},
		{"oversize", strings.Repeat(" ", maxResponseSize) + `{"status":"success"}`, http.StatusOK, ""},
		{"redirect", "", http.StatusTemporaryRedirect, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client := fakeClient(t, func(*http.Request) (*http.Response, error) {
				calls++
				resp := fakeHTTPResponse(test.code, test.body)
				resp.Header.Set("Location", "https://other.example.test/private")
				return resp, nil
			})
			result, err := client.Lookup(t.Context(), fixtureIdentity())
			if test.wantStatus == "" {
				if err == nil || strings.Contains(err.Error(), "provider details") || calls != 1 {
					t.Fatalf("got result %+v and error %v after %d HTTP calls", result, err, calls)
				}
			} else if err != nil || result.Status != test.wantStatus || len(result.Nutrients) != 0 || calls != 1 {
				t.Fatalf("got result %+v and error %v after %d HTTP calls", result, err, calls)
			}
		})
	}
}

func TestClientTimeoutThrottlingAndUserAgent(t *testing.T) {
	for _, agent := range []string{"", "  ", "Lately/0.1", "Lately/0.1 (not-an-email)", "Lately/0.1 (ops@example.test)\r\n"} {
		if _, err := New(agent); err == nil {
			t.Fatalf("accepted invalid User-Agent %q", agent)
		}
	}
	first, err := New(fixtureUserAgent)
	if err != nil {
		t.Fatal(err)
	}
	second, err := New(fixtureUserAgent)
	if err != nil {
		t.Fatal(err)
	}
	if first.gate != second.gate || first.gate.interval != 5*time.Second || first.http.Timeout != 5*time.Second {
		t.Fatalf("clients do not share the process interval or use the expected HTTP timeout")
	}
	gate := newRequestGate(time.Hour)
	called := 0
	client := fakeClient(t, func(*http.Request) (*http.Response, error) {
		called++
		return fakeHTTPResponse(http.StatusNotFound, ""), nil
	})
	client.gate = gate
	if _, err := client.Lookup(t.Context(), fixtureIdentity()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := client.Lookup(ctx, fixtureIdentity()); !errors.Is(err, context.DeadlineExceeded) || called != 1 {
		t.Fatalf("lookup during throttle = %v, HTTP requests = %d", err, called)
	}
	client = fakeClient(t, func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	client.http.Timeout = 20 * time.Millisecond
	if _, err := client.Lookup(t.Context(), fixtureIdentity()); err == nil {
		t.Fatal("timed out network request returned no error")
	}
}

func nutrient(code, unit string, amount int64) nutrition.ExternalNutrientCandidate {
	return nutrition.ExternalNutrientCandidate{NutrientCode: code, Unit: unit, AmountMilli: amount, BasisUnit: "g", BasisMilli: 100000}
}
