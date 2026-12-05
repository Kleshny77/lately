package httpapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestStockMealCommandsSurviveRequestAndReplyLossAcrossRestarts(t *testing.T) {
	config := testDatabase(t)
	store, pool := openStore(t, config)
	ctx := t.Context()
	const (
		resource   = "https://mcp.example.test/mcp"
		issuer     = "https://auth.example.test/realms/interruption"
		day        = "2024-02-29"
		recordTool = "record_stock_meal"
		checkTool  = "check_stock_meal_recording"
		adjustTool = "correct_meal_portion"
	)
	binding := mcpauth.GrantBinding{Issuer: issuer, Subject: owner, ClientID: "meal-interruption-client", Resource: resource}
	if _, err := pool.Exec(ctx, "INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)", issuer, owner); err != nil {
		t.Fatal(err)
	}
	scopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	if _, err := mcpauth.NewGrantStore(pool).Set(ctx, owner, binding, scopes); err != nil {
		t.Fatal(err)
	}
	product, err := store.CreateProduct(ctx, owner, "Тестовый йогурт")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordProductComposition(ctx, owner, product.ID, nutrition.ProductCompositionInput{
		SourceURL: "https://example.test/label",
		Nutrients: []nutrition.ProductNutrientInput{{
			NutrientCode: "protein", Unit: "g", AmountMilli: new(int64(12000)), BasisMilli: 100000, BasisUnit: "g",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	lot, created, err := store.ReceiveManualStockLot(ctx, owner, "interruption-purchase", nutrition.CreateManualStockLot{
		ProductID: product.ID, PurchasedAt: time.Date(2024, 2, 29, 8, 0, 0, 0, time.UTC), QuantityMilli: 2000, QuantityUnit: "piece",
	})
	if err != nil || !created {
		t.Fatalf("fixture lot was not created: %+v, %v", lot, err)
	}

	type service struct {
		rest   http.Handler
		pool   *pgxpool.Pool
		client *mcp.ClientSession
		loss   *stockMealReplyLoss
		stop   func()
	}
	start := func(store *nutrition.Store, db *pgxpool.Pool, credential string) service {
		t.Helper()
		verifier := oauthReadTestVerifier{credential: {Issuer: issuer, Subject: owner, ClientID: binding.ClientID, Scopes: scopes}}
		handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, mcpauth.NewGrantStore(db))
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		loss := &stockMealReplyLoss{mcpCredentialTransport: mcpCredentialTransport{key: credential}}
		client, err := mcp.NewClient(&mcp.Implementation{Name: "meal-interruption-test", Version: "0.1.0"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             server.URL + "/mcp",
			HTTPClient:           &http.Client{Transport: loss},
			DisableStandaloneSSE: true,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		stop := sync.OnceFunc(func() {
			_ = client.Close()
			server.Close()
			db.Close()
		})
		t.Cleanup(stop)
		return service{rest: NewHandler(store, testSessions{account: owner}), pool: db, client: client, loss: loss, stop: stop}
	}
	restart := func(active service, credential string) service {
		t.Helper()
		active.stop()
		reopened, db := openStore(t, config)
		return start(reopened, db, credential)
	}
	active := start(store, pool, "before-first-restart")
	expectLost := func(name string, args map[string]any, before bool) {
		t.Helper()
		want := errStockMealReplyLost
		if before {
			active.loss.beforeDelivery.Store(true)
			want = errStockMealRequestLost
		} else {
			active.loss.armed.Store(true)
		}
		reply, err := active.client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if !errors.Is(err, want) || reply != nil {
			t.Fatalf("%s did not see the injected transport failure: reply=%+v error=%v want=%v", name, reply, err, want)
		}
	}
	snapshot := func() nutrition.SyncSnapshot {
		t.Helper()
		return decode[nutrition.SyncSnapshot](t, request(active.rest, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	}
	expectWrites := func(operations, debits int, remaining int64) {
		t.Helper()
		var gotOperations, gotDebits int
		err := active.pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM meal_operations WHERE account_id=$1),
			(SELECT count(*) FROM meal_stock_debits WHERE account_id=$1)`, owner).Scan(&gotOperations, &gotDebits)
		if err != nil || gotOperations != operations || gotDebits != debits {
			t.Fatalf("unexpected stored writes: operations=%d/%d debits=%d/%d error=%v", gotOperations, operations, gotDebits, debits, err)
		}
		expectStockBalance(t, active.rest, lot.ID, remaining)
	}
	expectDay := func(wantCount, wantProtein int64) {
		t.Helper()
		total := decode[nutrition.Summary](t, request(active.rest, http.MethodGet, "/v1/nutrition/days/"+day, "", ""), http.StatusOK)
		if total.MealCount != wantCount || total.ProteinCount != wantCount ||
			(wantCount == 0 && total.KnownProtein != nil) ||
			(wantCount != 0 && (total.KnownProtein == nil || *total.KnownProtein != wantProtein)) {
			t.Fatalf("unexpected day total: %+v", total)
		}
	}

	createArgs := map[string]any{
		"idempotency_key": "interrupted-create", "name": product.Name, "date": day, "grams": 150, "product_id": product.ID,
		"stock_debit": map[string]any{"lot_id": lot.ID, "quantity_milli": "1000", "quantity_unit": "piece"},
	}
	checkCreate := func() checkedStockMealRecording {
		t.Helper()
		return decodeStockMealTool[checkedStockMealRecording](t, callMCPTool(t, active.client, checkTool, createArgs))
	}
	retryCreate := func() recordedStockMeal {
		t.Helper()
		return decodeStockMealTool[recordedStockMeal](t, callMCPTool(t, active.client, recordTool, createArgs))
	}
	expectLost(recordTool, createArgs, true)
	if checked := checkCreate(); checked.Status != "unconfirmed" || checked.Recording != nil {
		t.Fatalf("undelivered creation unexpectedly has a receipt: %+v", checked)
	}
	if before := snapshot(); before.Cursor != 0 || len(before.Meals) != 0 {
		t.Fatalf("undelivered creation changed history: %+v", before)
	}
	expectWrites(0, 0, 2000)
	expectDay(0, 0)

	expectLost(recordTool, createArgs, false)
	first := snapshot()
	if first.Cursor != 1 || len(first.Meals) != 1 || first.Meals[0].ID == "" || first.Meals[0].Revision != 1 ||
		first.Meals[0].Grams != 150 {
		t.Fatalf("successful but lost creation is not visible before retry: %+v", first)
	}
	mealPath := "/v1/meals/" + first.Meals[0].ID
	debit := nutrition.StockDebitState{Status: "completed", Debit: &nutrition.StockDebit{
		LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece",
	}}
	wantOriginal := recordedStockMeal{Meal: first.Meals[0], StockDebit: stockDebitResult(debit)}
	readHistory := func() []nutrition.Meal {
		t.Helper()
		return decode[[]nutrition.Meal](t, request(active.rest, http.MethodGet, mealPath+"/revisions", "", ""), http.StatusOK)
	}
	readMeal := func() nutrition.Meal {
		t.Helper()
		return decode[nutrition.Meal](t, request(active.rest, http.MethodGet, mealPath, "", ""), http.StatusOK)
	}
	expectWrites(1, 1, 1000)
	expectDay(1, 18000)

	active = restart(active, "after-create-loss")
	if checked := checkCreate(); checked.Status != "confirmed" || !reflect.DeepEqual(checked.Recording, &wantOriginal) {
		t.Fatalf("new connection could not recover the original creation receipt: %+v", checked)
	}
	if replay := retryCreate(); !reflect.DeepEqual(replay, wantOriginal) {
		t.Fatalf("create retry did not return the initial receipt: %+v", replay)
	}
	if after := snapshot(); !reflect.DeepEqual(after, first) {
		t.Fatalf("retry changed the committed creation snapshot: %+v", after)
	}
	expectWrites(1, 1, 1000)

	const correctionKey = "interrupted-correction"
	correction := correctionArguments(wantOriginal.Meal.ID, 100, 1, correctionKey)
	expectLost(adjustTool, correction, true)
	if current := readMeal(); !reflect.DeepEqual(current, wantOriginal.Meal) {
		t.Fatalf("an undelivered correction changed current revision: %+v", current)
	}
	if history := readHistory(); !reflect.DeepEqual(history, []nutrition.Meal{wantOriginal.Meal}) {
		t.Fatalf("an undelivered correction changed history: %+v", history)
	}
	if before := snapshot(); !reflect.DeepEqual(before, first) {
		t.Fatalf("an undelivered correction advanced the cursor: %+v", before)
	}
	expectWrites(1, 1, 1000)
	expectDay(1, 18000)

	expectLost(adjustTool, correction, false)
	corrected := readMeal()
	if corrected.ID != wantOriginal.Meal.ID || corrected.Revision != 2 || corrected.Grams != 100 ||
		corrected.Date != wantOriginal.Meal.Date || !corrected.RecordedAt.Equal(wantOriginal.Meal.RecordedAt) {
		t.Fatalf("lost correction response did not leave the committed revision: %+v", corrected)
	}
	wantHistory := []nutrition.Meal{wantOriginal.Meal, corrected}
	if history := readHistory(); !reflect.DeepEqual(history, wantHistory) {
		t.Fatalf("lost correction did not leave exactly two revisions before retry: %+v", history)
	}
	second := snapshot()
	if second.Cursor != 2 || !reflect.DeepEqual(second.Meals, []nutrition.Meal{corrected}) {
		t.Fatalf("corrected snapshot is not visible before replay: %+v", second)
	}
	expectWrites(2, 1, 1000)
	expectDay(1, 12000)

	active = restart(active, "after-correction-loss")
	if replay := decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, active.client, adjustTool, correction)); !reflect.DeepEqual(replay, corrected) {
		t.Fatalf("correction retry did not return its original result: %+v", replay)
	}
	expectMCPToolError(t, callMCPTool(t, active.client, adjustTool, correctionArguments(wantOriginal.Meal.ID, 110, 1, correctionKey)),
		apiError{Code: "operation_id_reused"})
	if replay := retryCreate(); !reflect.DeepEqual(replay, wantOriginal) {
		t.Fatalf("old creation retry returned the new revision instead of its original receipt: %+v", replay)
	}
	if current := readMeal(); !reflect.DeepEqual(current, corrected) {
		t.Fatalf("old creation retry replaced the current revision: %+v", current)
	}
	if history := readHistory(); !reflect.DeepEqual(history, wantHistory) {
		t.Fatalf("retries changed persistent revision history: %+v", history)
	}
	if after := snapshot(); !reflect.DeepEqual(after, second) {
		t.Fatalf("retries advanced the sync cursor: %+v", after)
	}
	expectMealStockDebit(t, request(active.rest, http.MethodGet, mealPath+"/stock-debit", "", ""), debit)
	expectWrites(2, 1, 1000)
	expectDay(1, 12000)
}
