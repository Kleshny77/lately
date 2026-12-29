package httpapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
)

func TestManualPurchaseRequiresInventoryScopeInAccessToken(t *testing.T) {
	const resource = "https://mcp.example.test/mcp"
	principal := mcpauth.Principal{Issuer: "https://auth.example.test", Subject: "test-owner", ClientID: "test-client", Scopes: []string{mcpauth.ScopeRead, mcpauth.ScopeWrite}}
	verifier := &oauthMCPVerifierStub{principal: principal}
	resolver := oauthGrantResolverFunc(func(context.Context, string, mcpauth.Principal) (mcpauth.Grant, error) {
		return mcpauth.Grant{AccountID: "synthetic-account", Scopes: []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}}, nil
	})
	handler, err := NewOAuthMCPHandler(nil, resource, principal.Issuer, verifier, resolver)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(t.Context(), server.URL+"/mcp", "synthetic-verified")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	tools, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == "record_receipt_label" || tool.Name == "record_manual_purchase" || tool.Name == "resolve_current_stock" || tool.Name == currentInventoryToolName {
			t.Fatalf("grant alone opened %s without inventory scope in the token", tool.Name)
		}
	}
	expectMCPToolUnavailable(t, client, "record_manual_purchase", map[string]any{})
	expectMCPToolUnavailable(t, client, "resolve_current_stock", map[string]any{"query": "йогурт"})
}

func TestManualPurchaseSchemaAndExactNumbers(t *testing.T) {
	const resource = "https://mcp.example.test/mcp"
	principal := mcpauth.Principal{Scopes: []string{mcpauth.ScopeInventoryWrite}}
	verifier := &oauthMCPVerifierStub{principal: principal}
	resolver := oauthGrantResolverFunc(func(context.Context, string, mcpauth.Principal) (mcpauth.Grant, error) {
		return mcpauth.Grant{AccountID: "synthetic-account", Scopes: []string{mcpauth.ScopeInventoryWrite}}, nil
	})
	handler, err := NewOAuthMCPHandler(nil, resource, "https://auth.example.test", verifier, resolver)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := mealMCPClient(t.Context(), server.URL+"/mcp", "synthetic-verified")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	tools, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	var purchase *mcp.Tool
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.Name == "record_manual_purchase" {
			purchase = tool
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"explain_current_stock", finishStockLotTool, currentInventoryToolName, packageTool, openStockBundleTool, "record_manual_purchase", "record_receipt_label", "resolve_current_stock", preparedBatchRepeatToolName, "set_stock_lot_expiry"}) || purchase == nil {
		t.Fatalf("unexpected inventory-only tools %+v", tools.Tools)
	}
	encoded, err := json.Marshal(purchase.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err = json.Unmarshal(encoded, &schema); err != nil {
		t.Fatal(err)
	}
	if len(schema["oneOf"].([]any)) != 2 {
		t.Fatalf("selection oneOf missing: %s", encoded)
	}
	properties := schema["properties"].(map[string]any)
	quantity := properties["quantity_milli"].(map[string]any)
	if quantity["maximum"] != float64(maxMCPSafeInteger) || quantity["minimum"] != float64(1) {
		t.Fatalf("unsafe quantity schema: %s", encoded)
	}
	if !reflect.DeepEqual(properties["quantity_unit"].(map[string]any)["enum"], []any{"g", "ml", "piece"}) {
		t.Fatalf("units differ: %s", encoded)
	}
	product := properties["product"].(map[string]any)["properties"].(map[string]any)
	identity := product["identity"].(map[string]any)["properties"].(map[string]any)
	variant := identity["variant"].(map[string]any)["properties"].(map[string]any)
	if variant["package_quantity_milli"].(map[string]any)["maximum"] != float64(maxMCPSafeInteger) {
		t.Fatalf("unsafe package size schema: %s", encoded)
	}
	if purchase.Annotations == nil || purchase.Annotations.OpenWorldHint == nil || !*purchase.Annotations.OpenWorldHint {
		t.Fatal("configured background search hidden by closed-world annotation")
	}
	valid := map[string]any{"idempotency_key": "synthetic-manual", "product_id": "00000000-0000-0000-0000-000000000001", "purchased_at": "2026-11-24T12:00:00Z", "quantity_milli": 1000, "quantity_unit": "piece"}
	for _, number := range []json.Number{"1.00000000000000001", "1e0"} {
		args := copyMCPArguments(valid)
		args["quantity_milli"] = number
		expectMCPToolError(t, callMCPTool(t, client, "record_manual_purchase", args), apiError{Code: "invalid_request", Field: "quantity_milli"})
	}
	for _, change := range []map[string]any{
		{"quantity_milli": maxMCPSafeInteger + 1},
		{"quantity_milli": 0},
		{"quantity_unit": "package"},
		{"product": nil},
		{"idempotency_key": "invalid key"},
		{"unexpected": "field"},
	} {
		args := copyMCPArguments(valid)
		for key, value := range change {
			args[key] = value
		}
		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "record_manual_purchase", Arguments: args})
		if err == nil && !result.IsError {
			t.Fatalf("unsafe request reached storage: %+v", args)
		}
	}
	missing := copyMCPArguments(valid)
	delete(missing, "product_id")
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "record_manual_purchase", Arguments: missing})
	if err == nil && !result.IsError {
		t.Fatal("unidentified purchase accepted")
	}
}
