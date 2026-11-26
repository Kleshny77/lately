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

func TestLookupComparesOnlyEquivalentProductNameTypography(t *testing.T) {
	for _, test := range []struct {
		name, local, catalog string
		matches              bool
	}{
		{"canonical Unicode", "Йогурт с мёдом", "И\u0306огурт с ме\u0308дом", true},
		{"typographic apostrophe", "Farmer's yoghurt", "Farmer’s yoghurt", true},
		{"typographic hyphen", "Яблоко-груша", "Яблоко‐груша", true},
		{"nonbreaking hyphen", "Яблоко-груша", "Яблоко‑груша", true},
		{"decimal percent", "Молоко 8,5%", "Молоко 8.5%", true},
		{"two fractional digits", "Йогурт 0,25%", "Йогурт 0.25%", true},
		{"whole words", "Яблочный йогурт", "Йогурт", false},
		{"different flavor", "Йогурт с малиной", "Йогурт с клубникой", false},
		{"word order", "Молоко цельное сгущенное", "Молоко сгущенное цельное", false},
		{"negation order", "Напиток без сахара с молоком", "Напиток с сахаром без молока", false},
		{"letter distinction", "Йогурт с мёдом", "Йогурт с медом", false},
		{"different percentage", "Молоко 8,5%", "Молоко 8.6%", false},
		{"missing percentage", "Молоко 8,5%", "Молоко 8,5", false},
		{"preserve printed precision", "Молоко 8,50%", "Молоко 8.5%", false},
		{"unproven separators", "Молоко 8,500%", "Молоко 8.500%", false},
		{"preserve article", "Смесь A8,5%", "Смесь A8.5%", false},
		{"punctuation carries meaning", "Молоко, без сахара", "Молоко без сахара", false},
		{"ranges preserve punctuation", "Напиток 3-5", "Напиток 3–5", false},
		{"incomplete catalog name", "Молоко", "", false},
		{"insufficient real catalog name", "Молоко цельное сгущенное с сахаром 8,5%", "Молоко сгущенное цельное с сахаром ГОСТ 31688-2012", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			identity := fixtureIdentity()
			identity.Variant.Name = test.local
			product := fixtureProduct()
			product["product_name"] = test.catalog
			body := productJSON(t, fixtureReturnedCode, product)
			client := fakeClient(t, func(*http.Request) (*http.Response, error) {
				return fakeHTTPResponse(http.StatusOK, body), nil
			})
			result, err := client.Lookup(t.Context(), identity)
			if err != nil {
				t.Fatal(err)
			}
			if test.matches {
				want := []nutrition.ExternalNutrientCandidate{nutrient("protein", "g", 4235)}
				if result.Status != "found" || !reflect.DeepEqual(result.Nutrients, want) {
					t.Fatalf("equivalent names returned %+v, want found with %+v", result, want)
				}
			} else if result.Status != "identity_mismatch" || len(result.Nutrients) != 0 {
				t.Fatalf("different or unproven names returned %+v", result)
			}
		})
	}
}

func TestLookupEquivalentProductNameDoesNotBypassIdentityGates(t *testing.T) {
	for _, test := range []struct {
		name, field string
		value       any
	}{
		{"conflicting GTIN", "code", "5901234123457"},
		{"different brand typography", "brands", "Farmer’s"},
		{"missing brand", "brands", ""},
		{"wrong printed mass", "quantity", "450 g"},
		{"wrong derived mass", "product_quantity", 450},
		{"missing derived mass", "product_quantity", nil},
		{"missing unit", "product_quantity_unit", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			identity := fixtureIdentity()
			identity.Variant.Name = "Йогурт‑десерт 8,5%"
			identity.Variant.Brand = "Farmer's"
			product := fixtureProduct()
			product["product_name"], product["brands"] = "Йогурт-десерт 8.5%", "Farmer's"
			product[test.field] = test.value
			body := productJSON(t, fixtureReturnedCode, product)
			client := fakeClient(t, func(*http.Request) (*http.Response, error) {
				return fakeHTTPResponse(http.StatusOK, body), nil
			})
			result, err := client.Lookup(t.Context(), identity)
			if err != nil || result.Status != "identity_mismatch" || len(result.Nutrients) != 0 {
				t.Fatalf("invalid identity returned %+v, %v", result, err)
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
		temporary  bool
		retryAfter time.Duration
	}{
		{"HTTP 404", "", http.StatusNotFound, "not_found", false, 0},
		{"HTTP 404 with v3 envelope", `{"status":"failure","result":{"id":"product_not_found"}}`, http.StatusNotFound, "not_found", false, 0},
		{"unauthorized", "provider details", http.StatusUnauthorized, "", false, 0},
		{"upstream timeout", "provider details", http.StatusRequestTimeout, "", true, 72 * time.Second},
		{"too many requests", "provider details", http.StatusTooManyRequests, "", true, 72 * time.Second},
		{"provider internal error", "provider details", http.StatusInternalServerError, "", true, 72 * time.Second},
		{"provider unavailable", "provider details", http.StatusServiceUnavailable, "", true, 72 * time.Second},
		{"malformed", `{"status":`, http.StatusOK, "", false, 0},
		{"missing status", `{"code":"4006381333931"}`, http.StatusOK, "", false, 0},
		{"old integer status", `{"status":1,"code":"4006381333931"}`, http.StatusOK, "", false, 0},
		{"failed envelope", `{"status":"failure","product":{}}`, http.StatusOK, "", false, 0},
		{"partial envelope with errors", `{"status":"success_with_errors","product":{}}`, http.StatusOK, "", false, 0},
		{"missing product", `{"status":"success"}`, http.StatusOK, "", false, 0},
		{"oversize", strings.Repeat(" ", maxResponseSize) + `{"status":"success"}`, http.StatusOK, "", false, 0},
		{"redirect", "", http.StatusTemporaryRedirect, "", false, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client := fakeClient(t, func(*http.Request) (*http.Response, error) {
				calls++
				resp := fakeHTTPResponse(test.code, test.body)
				resp.Header.Set("Location", "https://other.example.test/private")
				resp.Header.Set("Retry-After", "72")
				return resp, nil
			})
			result, err := client.Lookup(t.Context(), fixtureIdentity())
			if test.wantStatus == "" {
				if err == nil || strings.Contains(err.Error(), "provider details") || calls != 1 {
					t.Fatalf("got result %+v and error %v after %d HTTP calls", result, err, calls)
				}
				var temporary *nutrition.TemporaryNutrientSourceError
				if got := errors.As(err, &temporary); got != test.temporary || (got && temporary.RetryAfter != test.retryAfter) {
					t.Fatalf("got temporary error %+v, want temporary=%t retry-after=%s", temporary, test.temporary, test.retryAfter)
				}
			} else if err != nil || result.Status != test.wantStatus || len(result.Nutrients) != 0 || calls != 1 {
				t.Fatalf("got result %+v and error %v after %d HTTP calls", result, err, calls)
			}
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, time.November, 26, 10, 0, 0, 500_000_000, time.UTC)
	remaining := 90*time.Second + 500*time.Millisecond
	for _, test := range []struct {
		name, value  string
		want         time.Duration
		outsideRange bool
	}{
		{"decimal seconds", " 00120 ", 120 * time.Second, false},
		{"UTC date", now.Add(remaining).Format(http.TimeFormat), remaining, false},
		{"obsolete date", "Thursday, 26-Nov-26 10:01:31 GMT", remaining, false},
		{"past date", now.Add(-time.Second).Format(http.TimeFormat), 0, false},
		{"unrepresentable future date", "Fri, 31 Dec 9999 23:59:59 GMT", 0, true},
		{"zero", "0", 0, false},
		{"missing", "", 0, false},
		{"negative", "-60", 0, false},
		{"positive sign", "+60", 0, false},
		{"fraction", "1.5", 0, false},
		{"bad date", "tomorrow", 0, false},
		{"largest supported seconds", "9223372036", 9223372036 * time.Second, false},
		{"duration overflow", "9223372037", 0, true},
		{"seconds overflow", "18446744073709551616", 0, true},
		{"leading zeros", "0000000000000000000000000005", 5 * time.Second, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			delay, representable := parseRetryAfter(test.value, now)
			if delay != test.want || representable == test.outsideRange {
				t.Fatalf("parse Retry-After %q = %s, representable=%t, want %s, representable=%t",
					test.value, delay, representable, test.want, !test.outsideRange)
			}
		})
	}
}

func TestLookupRetriesRateLimitOnlyWithRepresentableDelay(t *testing.T) {
	for _, test := range []struct {
		name, header string
		wantRetry    bool
	}{
		{"excessive seconds", "9223372037", false},
		{"integer overflow", "18446744073709551616", false},
		{"excessive date", "Fri, 31 Dec 9999 23:59:59 GMT", false},
		{"malformed integer", "18446744073709551616 seconds", true},
		{"elapsed date", "Sun, 06 Nov 1994 08:49:37 GMT", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := fakeClient(t, func(*http.Request) (*http.Response, error) {
				response := fakeHTTPResponse(http.StatusTooManyRequests, "")
				response.Header.Set("Retry-After", test.header)
				return response, nil
			})
			_, err := client.Lookup(t.Context(), fixtureIdentity())
			var temporary *nutrition.TemporaryNutrientSourceError
			if retry := errors.As(err, &temporary); err == nil || retry != test.wantRetry ||
				strings.Contains(err.Error(), test.header) || (retry && temporary.RetryAfter != 0) {
				t.Fatalf("got error %v and retry=%t, want sanitized error with retry=%t", err, retry, test.wantRetry)
			}
		})
	}
}

type failingRead struct{ err error }

func (reader failingRead) Read([]byte) (int, error) { return 0, reader.err }

func TestLookupHandlesTransportAndInterruptedBody(t *testing.T) {
	for _, test := range []struct {
		name      string
		transport roundTripFunc
	}{
		{"transport", func(*http.Request) (*http.Response, error) {
			return nil, errors.New("private details from transport")
		}},
		{"truncated body", func(*http.Request) (*http.Response, error) {
			response := fakeHTTPResponse(http.StatusOK, "")
			response.Body = io.NopCloser(io.MultiReader(strings.NewReader(`{"status":`), failingRead{io.ErrUnexpectedEOF}))
			return response, nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := fakeClient(t, test.transport).Lookup(t.Context(), fixtureIdentity())
			var temporary *nutrition.TemporaryNutrientSourceError
			if !errors.As(err, &temporary) || temporary.RetryAfter != 0 ||
				strings.Contains(err.Error(), fixtureGTIN) || strings.Contains(err.Error(), "private details") {
				t.Fatalf("unclassified or unsanitized transport error: %v", err)
			}
		})
	}
}

func TestClientTimeoutThrottlingAndUserAgent(t *testing.T) {
	for _, agent := range []string{
		"", "  ", "Lately/0.1", "Lately/0.1 (not-an-email)", "Lately/0.1 (ops@example.test)\r\n",
		"Lately/0.1 (https:///contact)", "Lately/0.1 (https://user@example.test/contact)", "Lately/0.1 (file:///tmp/contact)",
	} {
		if _, err := New(agent); err == nil {
			t.Fatalf("accepted invalid User-Agent %q", agent)
		}
	}
	first, err := New(fixtureUserAgent)
	if err != nil {
		t.Fatal(err)
	}
	second, err := New("Lately/0.1 (https://example.test/contact)")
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
	var temporary *nutrition.TemporaryNutrientSourceError
	if _, err := client.Lookup(t.Context(), fixtureIdentity()); !errors.As(err, &temporary) {
		t.Fatalf("timed out network request returned %v, want temporary error", err)
	}
	client.http.Timeout = requestTimeout
	ctx, cancel = context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := client.Lookup(ctx, fixtureIdentity()); !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &temporary) {
		t.Fatalf("caller deadline returned %v, want only context.DeadlineExceeded", err)
	}
}

func nutrient(code, unit string, amount int64) nutrition.ExternalNutrientCandidate {
	return nutrition.ExternalNutrientCandidate{NutrientCode: code, Unit: unit, AmountMilli: amount, BasisUnit: "g", BasisMilli: 100000}
}
