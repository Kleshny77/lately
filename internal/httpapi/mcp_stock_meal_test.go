package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestRecordAndCompleteStockMealThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const resource = "https://mcp.example.test/mcp"
	const issuer = "https://auth.example.test/realms/pilot"
	const day = "2025-02-02"
	const recordTool, checkTool, completeTool = "record_stock_meal", "check_stock_meal_recording", "complete_meal_stock_debit"
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "stock-meal-client", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`,
		issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	all := []string{mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := grants.Set(ctx, owner, binding, all); err != nil {
		t.Fatal(err)
	}
	verifier := oauthReadTestVerifier{}
	for token, scopes := range map[string][]string{
		"both": all, "renewed": all, "meals": {mcpauth.ScopeWrite}, "stock": {mcpauth.ScopeInventoryWrite},
	} {
		verifier[token] = mcpauth.Principal{Issuer: issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes}
	}
	foreignBinding := mcpauth.GrantBinding{Issuer: issuer, Subject: "other-account", ClientID: "other-stock-meal-client", Resource: resource}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)`,
		issuer, foreignBinding.Subject); err != nil {
		t.Fatal(err)
	}
	if _, err := grants.Set(ctx, "other-account", foreignBinding, all); err != nil {
		t.Fatal(err)
	}
	verifier["foreign"] = mcpauth.Principal{Issuer: issuer, Subject: foreignBinding.Subject, ClientID: foreignBinding.ClientID, Scopes: all}
	mcpHandler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mcpHandler)
	t.Cleanup(server.Close)
	connect := func(token string) *mcp.ClientSession {
		t.Helper()
		client, err := mealMCPClient(ctx, server.URL+"/mcp", token)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	both := connect("both")
	expectDiscovery := func(client *mcp.ClientSession, allowed bool) {
		t.Helper()
		list, err := client.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{recordTool, checkTool, completeTool} {
			found := slices.ContainsFunc(list.Tools, func(tool *mcp.Tool) bool { return tool.Name == name })
			if found != allowed {
				t.Fatalf("unexpected discovery for %s: %v", name, list.Tools)
			}
			if !allowed {
				expectMCPToolUnavailable(t, client, name, map[string]any{})
			}
		}
	}
	expectDiscovery(both, true)
	expectDiscovery(connect("meals"), false)
	expectDiscovery(connect("stock"), false)

	rest := NewHandler(store, testSessions{account: owner})
	createProduct := func(account, name string) nutrition.Product {
		t.Helper()
		p, err := store.CreateProduct(ctx, account, name)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	north, south := createProduct(owner, "Тестовый йогурт Север"), createProduct(owner, "Тестовый йогурт Юг")
	foreign := createProduct("other-account", "Чужой товар")
	manualLot := func(account, key string, product nutrition.Product) nutrition.StockLot {
		t.Helper()
		lot, created, err := store.ReceiveManualStockLot(ctx, account, key, nutrition.CreateManualStockLot{
			ProductID: product.ID, PurchasedAt: time.Now().Add(-time.Hour), QuantityMilli: 1000, QuantityUnit: "piece",
		})
		if err != nil || !created {
			t.Fatalf("could not create fixture lot: %+v: %v", lot, err)
		}
		return lot
	}
	northLot := manualLot(owner, "north-lot", north)
	laterLot := manualLot(owner, "later-north-lot", north)
	wrongLot := manualLot(owner, "south-lot", south)
	foreignLot := manualLot("other-account", "foreign-lot", foreign)
	receipt := stockTestReceipt(t, rest, time.Now().Add(-time.Hour))
	unlinked := decode[nutrition.StockLot](t, request(rest, http.MethodPost, lotsPath, "",
		stockReceiptBody(receipt.ID, 1)), http.StatusCreated)
	version := decode[productCompositionResponse](t, request(rest, http.MethodPost,
		"/v1/products/"+north.ID+"/composition-versions", "stock-meal-label", confirmationBody), http.StatusCreated)

	const operation = "record-confirmed-package"
	const consumedAt, consumedUTC = "2025-02-02T01:20:00+03:00", "2025-02-01T22:20:00Z"
	wireDebit := func(lot string) map[string]any {
		return map[string]any{"lot_id": strings.ToUpper(lot), "quantity_milli": "1000", "quantity_unit": "piece"}
	}
	args := map[string]any{"idempotency_key": operation, "name": "  " + north.Name + " ", "date": day,
		"consumed_at": consumedAt, "grams": 180, "product_id": strings.ToUpper(north.ID), "stock_debit": wireDebit(northLot.ID)}
	expectError := func(tool string, arguments map[string]any, code, field string) {
		t.Helper()
		expectMCPToolError(t, callMCPTool(t, both, tool, arguments), apiError{Code: code, Field: field})
	}
	for _, spec := range []struct{ lot, code string }{
		{wrongLot.ID, "stock_product_mismatch"}, {unlinked.ID, "stock_product_mismatch"}, {foreignLot.ID, "stock_lot_not_found"},
	} {
		bad := copyMCPArguments(args)
		bad["stock_debit"] = wireDebit(spec.lot)
		expectError(recordTool, bad, spec.code, "")
	}
	bad := copyMCPArguments(args)
	delete(bad, "product_id")
	bad["composition_version_id"], bad["stock_debit"] = version.ID, wireDebit(wrongLot.ID)
	expectError(recordTool, bad, "stock_product_mismatch", "")
	bad = copyMCPArguments(args)
	bad["stock_debit"] = map[string]any{"lot_id": northLot.ID, "quantity_milli": "9223372036854775808", "quantity_unit": "piece"}
	expectError(recordTool, bad, "invalid_request", "stock_debit.quantity_milli")
	bad = copyMCPArguments(args)
	bad["grams"] = json.Number("180.0000000000000001")
	expectError(recordTool, bad, "invalid_request", "grams")
	bad = copyMCPArguments(args)
	bad["stock_debit"] = map[string]any{"lot_id": northLot.ID, "quantity_milli": "1000", "quantity_unit": "ml"}
	expectError(recordTool, bad, "stock_unit_mismatch", "")
	for _, change := range []map[string]any{
		{"stock_debit": nil}, {"stock_debit_pending_reason": "lot_unknown"}, {"account_id": "other-account"},
	} {
		bad := copyMCPArguments(args)
		for key, value := range change {
			bad[key] = value
		}
		result, err := both.CallTool(ctx, &mcp.CallToolParams{Name: recordTool, Arguments: bad})
		if err == nil && !result.IsError {
			t.Fatalf("invalid request reached the store: %+v", change)
		}
	}
	before := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if before.Cursor != 0 || len(before.Meals) != 0 {
		t.Fatalf("rejected commands changed food history: %+v", before)
	}
	for _, lot := range []nutrition.StockLot{northLot, laterLot, wrongLot, unlinked} {
		expectStockBalance(t, rest, lot.ID, lot.ReceivedQuantityMilli)
	}

	loss := &stockMealReplyLoss{mcpCredentialTransport: mcpCredentialTransport{key: "both"}}
	unreliable, err := mcp.NewClient(&mcp.Implementation{Name: "loss-test", Version: "0.1.0"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             server.URL + "/mcp",
		HTTPClient:           &http.Client{Transport: loss},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unreliable.Close() })
	loss.beforeDelivery.Store(true)
	if reply, err := unreliable.CallTool(ctx, &mcp.CallToolParams{Name: recordTool, Arguments: args}); !errors.Is(err, errStockMealRequestLost) || reply != nil {
		t.Fatalf("caller should lose the request before delivery: reply=%+v, error=%v", reply, err)
	}
	resumed := connect("renewed")
	unconfirmed := checkedStockMealRecording{Status: "unconfirmed"}
	if result := decodeStockMealTool[checkedStockMealRecording](t, callMCPTool(t, resumed, checkTool, args)); result != unconfirmed {
		t.Fatalf("a request that never reached the server should be unconfirmed: %+v", result)
	}
	if afterCheck := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK); !reflect.DeepEqual(afterCheck, before) {
		t.Fatalf("checking the lost request changed food history: %+v", afterCheck)
	}
	expectStockBalance(t, rest, northLot.ID, 1000)

	loss.armed.Store(true)
	if reply, err := unreliable.CallTool(ctx, &mcp.CallToolParams{Name: recordTool, Arguments: args}); !errors.Is(err, errStockMealReplyLost) || reply != nil {
		t.Fatalf("caller should lose the first completed response: reply=%+v, error=%v", reply, err)
	}
	committed := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if committed.Cursor != 1 || len(committed.Meals) != 1 || committed.Meals[0].ID == "" {
		t.Fatalf("meal should already be committed before retry: %+v", committed)
	}
	expectMealStockDebit(t, request(rest, http.MethodGet, "/v1/meals/"+committed.Meals[0].ID+"/stock-debit", "", ""),
		nutrition.StockDebitState{Status: "completed", Debit: &nutrition.StockDebit{
			LotID: northLot.ID, QuantityMilli: 1000, QuantityUnit: "piece",
		}})
	expectStockBalance(t, rest, northLot.ID, 0)

	reconnected := connect("renewed")
	result := decodeStockMealTool[checkedStockMealRecording](t, callMCPTool(t, reconnected, checkTool, args))
	if result.Status != "confirmed" || result.Recording == nil {
		t.Fatalf("reconnected client did not receive the original receipt: %+v", result)
	}
	otherResult := decodeStockMealTool[checkedStockMealRecording](t, callMCPTool(t, connect("foreign"), checkTool, args))
	if otherResult != unconfirmed {
		t.Fatalf("different account received an unexpected receipt: %+v", otherResult)
	}
	otherREST := NewHandler(store, testSessions{account: "other-account"})
	if otherSnapshot := decode[nutrition.SyncSnapshot](t, request(otherREST, http.MethodGet, snapshotPath, "", ""), http.StatusOK); otherSnapshot.Cursor != 0 || len(otherSnapshot.Meals) != 0 {
		t.Fatalf("check in another account changed food history: %+v", otherSnapshot)
	}
	expectStockBalance(t, otherREST, foreignLot.ID, 1000)
	if afterCheck := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK); !reflect.DeepEqual(afterCheck, committed) {
		t.Fatalf("checking the committed request changed food history: %+v", afterCheck)
	}
	expectStockBalance(t, rest, northLot.ID, 0)
	recorded := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, reconnected, recordTool, args))
	if !reflect.DeepEqual(recorded, *result.Recording) {
		t.Fatalf("the exact retry and lookup returned different original results: %+v, %+v", recorded, result)
	}
	if !reflect.DeepEqual(recorded.Meal, committed.Meals[0]) || recorded.Meal.Date != day || recorded.Meal.RecordedAt.IsZero() ||
		recorded.Meal.ConsumedAt == nil || recorded.Meal.ConsumedAt.Format(time.RFC3339) != consumedUTC ||
		recorded.Meal.Grams != 180 || recorded.Meal.Revision != 1 || recorded.Meal.ProductID == nil || *recorded.Meal.ProductID != north.ID ||
		recorded.Meal.ProteinMg == nil || *recorded.Meal.ProteinMg != 21600 ||
		!reflect.DeepEqual(recorded.StockDebit, mcpStockDebitState{Status: "completed", Debit: &mcpStockDebit{
			LotID: northLot.ID, QuantityMilli: "1000", QuantityUnit: "piece",
		}}) {
		t.Fatalf("unexpected original meal receipt: %+v", recorded)
	}
	expectStockBalance(t, rest, northLot.ID, 0)
	batchReplayArgs := copyMCPArguments(args)
	batchReplayArgs["consumed_at"] = consumedUTC
	batchReplay := decodeStockMealTool[recordMealItemsResult](t, callMCPTool(t, reconnected, "record_meal_items",
		map[string]any{"items": []map[string]any{{"recording": batchReplayArgs}}}))
	if len(batchReplay.Items) != 1 || batchReplay.Items[0].Status != "recorded" || !reflect.DeepEqual(batchReplay.Items[0].Recording, &recorded) {
		t.Fatalf("batch replay of the original stock recording changed the receipt: %+v", batchReplay)
	}
	body := fmt.Sprintf(`{"name":%q,"date":%q,"consumed_at":%q,"grams":180,"product_id":%q,"stock_debit":%s}`,
		north.Name, day, consumedUTC, north.ID, completeDebitBody(northLot.ID, 1000, "piece"))
	restReplay := decode[nutrition.Meal](t, request(rest, http.MethodPost, "/v1/meals", operation, body), http.StatusCreated)
	if !reflect.DeepEqual(restReplay, recorded.Meal) {
		t.Fatalf("MCP and REST did not share the operation: %+v", restReplay)
	}
	bad = copyMCPArguments(args)
	bad["grams"] = 181
	expectError(recordTool, bad, "operation_id_reused", "")
	expectError(checkTool, bad, "operation_id_reused", "")
	bad["grams"] = json.Number("180.0000000000000001")
	expectError(checkTool, bad, "invalid_request", "grams")
	bad["grams"] = 181
	bad["idempotency_key"] = "try-depleted-lot"
	expectError(recordTool, bad, "insufficient_stock", "")

	pendingArgs := map[string]any{"idempotency_key": "pending-package", "name": north.Name, "date": day, "grams": 90,
		"composition_version_id": version.ID, "stock_debit_pending_reason": "lot_unknown"}
	pending := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, both, recordTool, pendingArgs))
	if pending.Meal.ID == recorded.Meal.ID || pending.Meal.Date != day ||
		!reflect.DeepEqual(pending.StockDebit, mcpStockDebitState{Status: "pending", Reason: "lot_unknown"}) {
		t.Fatalf("unexpected pending meal: %+v", pending)
	}
	foreignMeal, err := store.Create(ctx, "other-account", "other-meal", nutrition.CreateMeal{
		Name: "Чужая еда", Date: day, Grams: 50, StockDebitPendingReason: new("lot_unknown"),
	})
	if err != nil {
		t.Fatal(err)
	}
	completeArgs := wireDebit(laterLot.ID)
	completeArgs["meal_id"] = strings.ToUpper(pending.Meal.ID)
	for _, spec := range []struct{ meal, lot, code string }{
		{pending.Meal.ID, wrongLot.ID, "stock_product_mismatch"},
		{pending.Meal.ID, unlinked.ID, "stock_product_mismatch"},
		{pending.Meal.ID, foreignLot.ID, "stock_lot_not_found"},
		{foreignMeal.ID, laterLot.ID, "meal_not_found"},
		{recorded.Meal.ID, laterLot.ID, "stock_debit_not_pending"},
	} {
		bad := wireDebit(spec.lot)
		bad["meal_id"] = spec.meal
		expectError(completeTool, bad, spec.code, "")
	}
	expectStockBalance(t, rest, laterLot.ID, 1000)
	expectStockBalance(t, rest, wrongLot.ID, 1000)
	expectStockBalance(t, rest, unlinked.ID, unlinked.ReceivedQuantityMilli)

	completed := decodeStockMealTool[completedStockMealDebit](t, callMCPTool(t, both, completeTool, completeArgs))
	if completed.MealID != pending.Meal.ID || !reflect.DeepEqual(completed.StockDebit, mcpStockDebitState{
		Status: "completed", Debit: &mcpStockDebit{LotID: laterLot.ID, QuantityMilli: "1000", QuantityUnit: "piece"},
	}) {
		t.Fatalf("unexpected completed debit: %+v", completed)
	}
	replayed := decodeStockMealTool[completedStockMealDebit](t, callMCPTool(t, both, completeTool, completeArgs))
	if !reflect.DeepEqual(replayed, completed) {
		t.Fatalf("repeat after the lot was drained changed the result: %+v", replayed)
	}
	stockPath := "/v1/meals/" + pending.Meal.ID + "/stock-debit"
	expectMealStockDebit(t, request(rest, http.MethodPut, stockPath, "", completeDebitBody(laterLot.ID, 1000, "piece")),
		nutrition.StockDebitState{Status: "completed", Debit: &nutrition.StockDebit{
			LotID: laterLot.ID, QuantityMilli: 1000, QuantityUnit: "piece",
		}})
	changed := copyMCPArguments(completeArgs)
	changed["quantity_milli"] = "500"
	expectError(completeTool, changed, "stock_debit_already_completed", "")
	pendingReplay := decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, both, recordTool, pendingArgs))
	if !reflect.DeepEqual(pendingReplay, pending) {
		t.Fatalf("create replay must report its initial pending receipt: %+v", pendingReplay)
	}
	checkedPending := decodeStockMealTool[checkedStockMealRecording](t, callMCPTool(t, reconnected, checkTool, pendingArgs))
	if checkedPending.Status != "confirmed" || !reflect.DeepEqual(checkedPending.Recording, &pending) {
		t.Fatalf("lookup must report the original pending receipt: %+v", checkedPending)
	}
	expectStockBalance(t, rest, laterLot.ID, 0)
	after := decode[nutrition.SyncSnapshot](t, request(rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	summary := decode[nutrition.Summary](t, request(rest, http.MethodGet, "/v1/nutrition/days/"+day, "", ""), http.StatusOK)
	if after.Cursor != 2 || len(after.Meals) != 2 || !slices.ContainsFunc(after.Meals, func(m nutrition.Meal) bool {
		return reflect.DeepEqual(m, pending.Meal)
	}) || summary.MealCount != 2 || summary.ProteinCount != 2 || summary.KnownProtein == nil || *summary.KnownProtein != 32400 {
		t.Fatalf("stock confirmations should preserve the two original meals and day totals: %+v, %+v", after, summary)
	}

	const correctionOperation = "correct-existing-portion"
	if _, err := store.Correct(ctx, owner, correctionOperation, recorded.Meal.ID, nutrition.CorrectPortion{
		Grams: 175, Revision: recorded.Meal.Revision,
	}); err != nil {
		t.Fatal(err)
	}
	otherCommand := copyMCPArguments(args)
	otherCommand["idempotency_key"] = correctionOperation
	expectError(checkTool, otherCommand, "operation_id_reused", "")

	if _, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeWrite}); err != nil {
		t.Fatal(err)
	}
	expectDiscovery(both, false)
	if err := grants.Revoke(ctx, owner, binding); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{recordTool, checkTool, completeTool} {
		rpc := fmt.Sprintf(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":%q,"arguments":{}}}`, name)
		expectStatus(t, requestWithToken(mcpHandler, "both", http.MethodPost, resource, "", rpc), http.StatusUnauthorized)
	}
}

var errStockMealRequestLost = errors.New("injected loss of stock meal request before delivery")
var errStockMealReplyLost = errors.New("injected loss of completed stock meal response")

type stockMealReplyLoss struct {
	mcpCredentialTransport
	beforeDelivery atomic.Bool
	armed          atomic.Bool
}

func (loss *stockMealReplyLoss) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && loss.beforeDelivery.CompareAndSwap(true, false) {
		_ = req.Body.Close()
		return nil, errStockMealRequestLost
	}
	response, err := loss.mcpCredentialTransport.RoundTrip(req)
	if err != nil || req.Method != http.MethodPost || response.StatusCode != http.StatusOK ||
		!loss.armed.CompareAndSwap(true, false) {
		return response, err
	}
	defer response.Body.Close()
	// The real server produced its full response, but the caller never receives it.
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		return nil, err
	}
	return nil, errStockMealReplyLost
}

func decodeStockMealTool[T any](t *testing.T, response *mcp.CallToolResult) T {
	t.Helper()
	var result T
	if response.IsError {
		t.Fatalf("unexpected stock tool error: %+v", response)
	}
	data, err := json.Marshal(response.StructuredContent)
	if err == nil {
		err = json.Unmarshal(data, &result)
	}
	if err != nil {
		t.Fatal(err)
	}
	return result
}
