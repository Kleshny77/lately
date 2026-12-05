package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/accounts"
	"lately/internal/nutrition"
)

const initializeMCP = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"0.1.0"}}}`

func syntheticMCPToken(prefix string) string {
	return prefix + base64.RawURLEncoding.EncodeToString(make([]byte, mcpCredentialSize))
}

func TestMealMCPHTTPBoundary(t *testing.T) {
	key := syntheticMCPToken(mcpReadTokenPrefix)
	hash := sha256.Sum256([]byte(key))
	server := httptest.NewServer(NewMealMCPHandler(nil, owner, &hash, nil))
	t.Cleanup(server.Close)

	for _, tc := range []struct {
		name    string
		headers []string
		host    string
		origin  string
		body    string
		want    int
	}{
		{name: "no credential", want: http.StatusUnauthorized},
		{name: "bad digest", headers: []string{mcpReadTokenPrefix + strings.Repeat("E", 43)}, want: http.StatusUnauthorized},
		{name: "invalid encoding", headers: []string{key[:len(key)-1] + "="}, want: http.StatusUnauthorized},
		{name: "application session", headers: []string{strings.Repeat("A", 43)}, want: http.StatusUnauthorized},
		{name: "multiple credentials", headers: []string{key, key}, want: http.StatusUnauthorized},
		{name: "external origin", headers: []string{key}, origin: "https://example.invalid", want: http.StatusForbidden},
		{name: "external host", headers: []string{key}, host: "example.invalid", want: http.StatusForbidden},
		{name: "native", headers: []string{key}, want: http.StatusOK},
		{name: "same origin", headers: []string{key}, origin: server.URL, want: http.StatusOK},
		{name: "oversized body", headers: []string{key}, body: initializeMCP + strings.Repeat(" ", maxMCPRequestBytes), want: http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if body == "" {
				body = initializeMCP
			}
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
			request.Host = tc.host
			if tc.origin != "" {
				request.Header.Set("Origin", tc.origin)
			}
			for _, value := range tc.headers {
				request.Header.Add("Authorization", "Bearer "+value)
			}
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != tc.want || !strings.Contains(response.Header.Get("Cache-Control"), "no-store") {
				t.Fatalf("got %d with %q cache policy, want %d with no-store", response.StatusCode, response.Header.Get("Cache-Control"), tc.want)
			}
		})
	}
}

type mcpCredentialTransport struct{ key string }

func (transport mcpCredentialTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	copy := request.Clone(request.Context())
	copy.Header.Set("Authorization", "Bearer "+transport.key)
	return http.DefaultTransport.RoundTrip(copy)
}

func TestReadOneMealThroughMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	verifier, err := accounts.NewDevVerifier("synthetic-development-key")
	if err != nil {
		t.Fatal(err)
	}
	sessions := accounts.NewService(pool, verifier, owner)
	rest := NewHandler(store, sessions)
	session, err := sessions.Login(t.Context(), "synthetic-development-key")
	if err != nil {
		t.Fatal(err)
	}
	key := syntheticMCPToken(mcpReadTokenPrefix)
	hash := sha256.Sum256([]byte(key))
	handler := NewMealMCPHandler(store, owner, &hash, nil)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	if _, err := mealMCPClient(t.Context(), server.URL, session.AccessToken); err == nil {
		t.Fatal("normal session token opened an MCP session")
	}
	client, err := mealMCPClient(t.Context(), server.URL, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	tools, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 4 || tools.Tools[0].Name != dailyProteinChangeTool || tools.Tools[1].Name != wakeFoodDayToolName ||
		tools.Tools[2].Name != "get_meal" || tools.Tools[3].Name != listMealsForDateTool ||
		tools.Tools[0].Annotations == nil || !tools.Tools[0].Annotations.ReadOnlyHint ||
		tools.Tools[1].Annotations == nil || !tools.Tools[1].Annotations.ReadOnlyHint ||
		tools.Tools[2].Annotations == nil || !tools.Tools[2].Annotations.ReadOnlyHint ||
		tools.Tools[3].Annotations == nil || !tools.Tools[3].Annotations.ReadOnlyHint {
		t.Fatalf("unexpected MCP tools: %+v", tools.Tools)
	}

	zero, positive := 0, 12500
	product, err := store.CreateProductCard(t.Context(), owner, nutrition.CreateProduct{Name: "Тестовый попкорн"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		protein   *int
		productID *string
		estimate  *nutrition.ProteinEstimate
	}{
		{name: "unknown"},
		{name: "zero", protein: &zero},
		{name: "known", protein: &positive},
		{name: "estimated", productID: &product.ID, estimate: &nutrition.ProteinEstimate{
			ProteinMgPer100g: &positive, SourceURL: "https://example.test/reference",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meal, err := store.Create(t.Context(), owner, "mcp-"+tc.name, nutrition.CreateMeal{
				Name: "Тестовый попкорн", Date: "2026-11-24", Grams: 56, ProteinMgPer100g: tc.protein,
				ProductID: tc.productID, ProteinEstimate: tc.estimate,
			})
			if err != nil {
				t.Fatal(err)
			}
			meal, err = store.Correct(t.Context(), owner, "mcp-correction-"+tc.name, meal.ID, nutrition.CorrectPortion{Revision: meal.Revision, Grams: 28})
			if err != nil {
				t.Fatal(err)
			}
			result := callMCPTool(t, client, "get_meal", map[string]any{"meal_id": strings.ToUpper(meal.ID)})
			want := decode[map[string]any](t, requestWithToken(rest, session.AccessToken, http.MethodGet, "/v1/meals/"+meal.ID, "", ""), http.StatusOK)
			if result.IsError || !reflect.DeepEqual(result.StructuredContent, want) {
				t.Fatalf("MCP result %+v differs from REST result %+v", result, want)
			}
			expectStatus(t, requestWithToken(rest, key, http.MethodGet, "/v1/meals/"+meal.ID, "", ""), http.StatusUnauthorized)
			expectStatus(t, requestWithToken(rest, key, http.MethodPatch, "/v1/meals/"+meal.ID+"/portion", "mcp-unauthorized", `{"revision":2,"grams":99}`), http.StatusUnauthorized)
		})
	}

	pinnedMeal := func(account, source string) nutrition.Meal {
		t.Helper()
		pinnedProduct, err := store.CreateProduct(t.Context(), account, "Продукт для закреплённой версии")
		if err != nil {
			t.Fatal(err)
		}
		version, err := store.RecordProductComposition(t.Context(), account, pinnedProduct.ID, nutrition.ProductCompositionInput{
			SourceURL: source, Nutrients: []nutrition.ProductNutrientInput{
				{NutrientCode: "protein", Unit: "g", AmountMilli: new(int64(0)), BasisMilli: 100_000, BasisUnit: "g"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		meal, err := store.Create(t.Context(), account, "mcp-pinned-zero", nutrition.CreateMeal{
			Name: pinnedProduct.Name, Date: "2026-11-24", Grams: 25, CompositionVersionID: &version.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		return meal
	}
	const legacySource = "https://example.test/legacy-composition"
	legacy := pinnedMeal(owner, legacySource)
	detail := decodeStockMealTool[getMealResult](t, callMCPTool(t, client, "get_meal", map[string]any{"meal_id": legacy.ID}))
	if legacy.ProductID != nil || legacy.ProteinMg == nil || *legacy.ProteinMg != 0 ||
		!reflect.DeepEqual(detail.Meal, legacy) || detail.ConfirmedProteinSourceURL != legacySource {
		t.Fatalf("pinned zero without a product ID did not return its composition source: %+v", detail)
	}
	otherMeal := pinnedMeal("other-account", "https://example.test/foreign-composition")
	deletedMeal, err := store.Create(t.Context(), owner, "mcp-deleted", nutrition.CreateMeal{
		Name: "Удалённая тестовая запись", Date: "2026-11-24", Grams: 25,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(t.Context(), owner, "mcp-delete", deletedMeal.ID, deletedMeal.Revision); err != nil {
		t.Fatal(err)
	}
	missing := callMCPTool(t, client, "get_meal", map[string]any{"meal_id": "00000000-0000-0000-0000-000000000001"})
	if !missing.IsError || missing.StructuredContent != nil ||
		len(missing.Content) != 1 {
		t.Fatalf("unexpected missing-record result: %+v", missing)
	}
	if detail, ok := missing.Content[0].(*mcp.TextContent); !ok || detail.Text != "meal_not_found" {
		t.Fatalf("unexpected missing-record detail: %+v", missing.Content[0])
	}
	for _, id := range []string{otherMeal.ID, deletedMeal.ID, "not-a-uuid"} {
		if result := callMCPTool(t, client, "get_meal", map[string]any{"meal_id": id}); !reflect.DeepEqual(result, missing) {
			t.Fatalf("different result for inaccessible record %q: %+v", id, result)
		}
	}
	args := map[string]any{"meal_id": otherMeal.ID, "account_id": "other-account"}
	if result := callMCPTool(t, client, "get_meal", args); !result.IsError || result.StructuredContent != nil {
		t.Fatalf("unexpected result with an account argument: %+v", result)
	}
}

func mealMCPClient(ctx context.Context, endpoint, key string) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.1.0"}, nil)
	return client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           &http.Client{Transport: mcpCredentialTransport{key}},
		DisableStandaloneSSE: true,
	}, nil)
}

func callMCPTool(t *testing.T, client *mcp.ClientSession, name string, arguments map[string]any) *mcp.CallToolResult {
	t.Helper()
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		t.Fatal(err)
	}
	return result
}
