package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestRepeatPreparedBatchHTTPAndOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const (
		dish       = "Сырники"
		foreign    = "other-account"
		date       = "2026-11-24"
		missingID  = "00000000-0000-0000-0000-000000000001"
		qty        = 250000
		mcpIssuer  = "https://auth.example.test/realms/pilot"
		mcpAddress = "https://mcp.example.test/mcp"
	)
	ownerREST := NewHandler(store, testSessions{account: owner})
	foreignREST := NewHandler(store, testSessions{account: foreign})

	makeProduct := func(account string, packageGrams int64) nutrition.Product {
		t.Helper()
		product, err := store.CreateProductCard(ctx, account, nutrition.CreateProduct{
			Name: "Тестовый творог 5%",
			Identity: &nutrition.ProductIdentity{Variant: &nutrition.ProductVariant{
				Brand: "Тест", Name: "Творог 5%", PackageQuantityMilli: packageGrams, PackageUnit: "g",
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		nutrients := []nutrition.ProductNutrientInput{
			{NutrientCode: "energy", AmountMilli: new(int64(122000)), Unit: "kcal", BasisMilli: 100000, BasisUnit: "g"},
			{NutrientCode: "protein", AmountMilli: new(int64(17000)), Unit: "g", BasisMilli: 100000, BasisUnit: "g"},
			{NutrientCode: "fat", AmountMilli: new(int64(5000)), Unit: "g", BasisMilli: 100000, BasisUnit: "g"},
			{NutrientCode: "carbohydrate", AmountMilli: new(int64(2000)), Unit: "g", BasisMilli: 100000, BasisUnit: "g"},
		}
		if _, err := store.RecordProductComposition(ctx, account, product.ID, nutrition.ProductCompositionInput{
			SourceURL: "https://example.test/label", Nutrients: nutrients,
		}); err != nil {
			t.Fatal(err)
		}
		return product
	}
	lot := func(account string, product nutrition.Product, key string, amount int64) nutrition.StockLot {
		t.Helper()
		result, _, err := store.ReceiveManualStockLot(ctx, account, key, nutrition.CreateManualStockLot{
			ProductID: product.ID, PurchasedAt: time.Now().Add(-time.Hour), QuantityMilli: amount, QuantityUnit: "g",
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	debit := func(lot nutrition.StockLot) nutrition.StockDebit {
		return nutrition.StockDebit{LotID: lot.ID, QuantityUnit: "g", QuantityMilli: qty}
	}
	createSource := func(handler http.Handler, oldLot nutrition.StockLot) nutrition.PreparedBatch {
		t.Helper()
		return decode[nutrition.PreparedBatch](t, request(handler, http.MethodPost, preparedBatchesPath, "old-cook",
			preparedBatchBody(t, dish, new(300), debit(oldLot))), http.StatusCreated)
	}
	product := makeProduct(owner, qty)
	oldLot := lot(owner, product, "old-tvorog", qty)
	source := createSource(ownerREST, oldLot)
	fresh := lot(owner, product, "fresh-tvorog", 300000)
	differentVariant := lot(owner, makeProduct(owner, 400000), "other-size", 400000)
	foreignSource := createSource(foreignREST, lot(foreign, makeProduct(foreign, qty), "foreign-tvorog", qty))
	path := preparedBatchesPath + "/" + source.ID
	previewPath, repeatPath := path+"/repeat-preview", path+"/repeat"
	listPath := preparedBatchesPath + "?name=" + url.QueryEscape("  сырники  ")
	expectStatus(t, request(ownerREST, http.MethodPost, path+"/portions", "eat-original", preparedPortionBody("whole", 1, 2)), http.StatusCreated)
	original := decode[nutrition.PreparedBatch](t, request(ownerREST, http.MethodGet, path, "", ""), http.StatusOK)
	if original.RemainingFraction != (nutrition.PreparedBatchFraction{Numerator: 1, Denominator: 2}) {
		t.Fatalf("expected a partly eaten source batch: %+v", original)
	}
	snapshot := func() nutrition.SyncSnapshot {
		t.Helper()
		return decode[nutrition.SyncSnapshot](t, request(ownerREST, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	}
	summary := func() nutrition.Summary {
		t.Helper()
		return decode[nutrition.Summary](t, request(ownerREST, http.MethodGet, "/v1/nutrition/days/"+date, "", ""), http.StatusOK)
	}
	before, beforeSummary := snapshot(), summary()

	expectUnauthorized(t, requestWithToken(ownerREST, "", http.MethodGet, listPath, "", ""))
	expectUnauthorized(t, requestWithToken(ownerREST, "", http.MethodGet, previewPath, "", ""))
	expectStockError(t, request(ownerREST, http.MethodGet, listPath+"&name=duplicate", "", ""), http.StatusBadRequest, "invalid_request", "query")
	list := decode[[]nutrition.PreparedBatchSource](t, request(ownerREST, http.MethodGet, listPath, "", ""), http.StatusOK)
	if len(list) != 1 || list[0].ID != source.ID || list[0].Name != dish || !list[0].PreparedAt.Equal(source.PreparedAt) {
		t.Fatalf("unexpected account-scoped sources: %+v", list)
	}
	var emptyList []nutrition.PreparedBatchSource = []nutrition.PreparedBatchSource{}
	empty := decode[[]nutrition.PreparedBatchSource](t, request(ownerREST, http.MethodGet, preparedBatchesPath+"?name=missing", "", ""), http.StatusOK)
	if !reflect.DeepEqual(empty, emptyList) {
		t.Fatalf("expected an empty array for unknown dish, got %#v", empty)
	}
	preview := func() nutrition.PreparedBatchRepeatPreview {
		t.Helper()
		return decode[nutrition.PreparedBatchRepeatPreview](t, request(ownerREST, http.MethodGet, previewPath, "", ""), http.StatusOK)
	}
	plan := preview()
	if plan.Source.ID != source.ID || len(plan.Ingredients) != 1 ||
		plan.Ingredients[0].ProductID != product.ID || plan.Ingredients[0].LotID != fresh.ID ||
		plan.Ingredients[0].QuantityMilli != qty || plan.Ingredients[0].QuantityUnit != "g" || plan.Ingredients[0].Status != "matched" {
		t.Fatalf("expected only the new exact package, got %+v", plan)
	}
	expectStockBalance(t, ownerREST, fresh.ID, 300000)
	for _, id := range []string{foreignSource.ID, missingID} {
		expectStockError(t, request(ownerREST, http.MethodGet, preparedBatchesPath+"/"+id+"/repeat-preview", "", ""),
			http.StatusNotFound, "prepared_batch_not_found", "")
	}

	grants := mcpauth.NewGrantStore(pool)
	verifier := oauthReadTestVerifier{}
	makeBinding := func(account string, scopes []string) mcpauth.GrantBinding {
		t.Helper()
		binding := mcpauth.GrantBinding{Issuer: mcpIssuer, Resource: mcpAddress, Subject: account, ClientID: account + "-repeat"}
		if _, err := pool.Exec(ctx, "INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)",
			binding.Issuer, binding.Subject, account); err != nil {
			t.Fatal(err)
		}
		if _, err := grants.Set(ctx, account, binding, scopes); err != nil {
			t.Fatal(err)
		}
		verifier[account] = mcpauth.Principal{Issuer: mcpIssuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes}
		return binding
	}
	binding := makeBinding(owner, []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite})
	makeBinding(foreign, []string{mcpauth.ScopeInventoryWrite})
	verifier["meals"] = mcpauth.Principal{Issuer: mcpIssuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: []string{mcpauth.ScopeRead}}
	verifier["meal-write"] = mcpauth.Principal{Issuer: mcpIssuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: []string{mcpauth.ScopeWrite}}
	verifier["stock"] = mcpauth.Principal{Issuer: mcpIssuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: []string{mcpauth.ScopeInventoryWrite}}
	var cookingAllowed atomic.Bool
	resolver := oauthGrantResolverFunc(func(ctx context.Context, resource string, principal mcpauth.Principal) (mcpauth.Grant, error) {
		grant, err := grants.Resolve(ctx, resource, principal)
		grant.CanRepeatCooking = grant.AccountID == owner && cookingAllowed.Load()
		return grant, err
	})
	mcpHandler, err := NewOAuthMCPHandler(store, mcpAddress, mcpIssuer, verifier, resolver)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mcpHandler)
	t.Cleanup(server.Close)
	connect := func(credential string) *mcp.ClientSession {
		t.Helper()
		client, err := mealMCPClient(ctx, server.URL+"/mcp", credential)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	stockClient := connect("stock")
	tools, err := stockClient.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range tools.Tools {
		if tool.Name == preparedBatchRepeatToolName {
			found = tool.Annotations != nil && tool.Annotations.ReadOnlyHint
		}
	}
	if !found {
		t.Fatal("expected the inventory tool to be read-only")
	}
	nameArgs := map[string]any{"name": dish}
	idArgs := map[string]any{"source_batch_id": source.ID}
	expectMCPToolUnavailable(t, connect("meals"), preparedBatchRepeatToolName, nameArgs)
	expectMCPToolUnavailable(t, stockClient, preparedBatchRepeatToolName, map[string]any{"name": dish, "source_batch_id": source.ID})
	expectMCPToolUnavailable(t, stockClient, preparedBatchRepeatToolName, map[string]any{"source_batch_id": source.ID, "same_recipe": true})
	result := decodeStockMealTool[preparedBatchRepeatResult](t, callMCPTool(t, stockClient, preparedBatchRepeatToolName, nameArgs))
	if result.Sources == nil || !reflect.DeepEqual(*result.Sources, list) || result.Preview != nil {
		t.Fatalf("MCP lookup should return only source options: %+v", result)
	}
	result = decodeStockMealTool[preparedBatchRepeatResult](t, callMCPTool(t, stockClient, preparedBatchRepeatToolName, idArgs))
	if result.Preview == nil || result.Sources != nil || len(result.Preview.Ingredients) != 1 ||
		result.Preview.Ingredients[0].LotID != fresh.ID || result.Preview.Ingredients[0].QuantityMilli != "250000" {
		t.Fatalf("MCP preview disagrees with REST plan: %+v", result)
	}
	sameRecipe := map[string]any{"name": dish, "same_recipe": true}
	implied := decodeStockMealTool[preparedBatchRepeatResult](t, callMCPTool(t, stockClient, preparedBatchRepeatToolName, sameRecipe))
	if !reflect.DeepEqual(implied, result) {
		t.Fatalf("explicit same recipe should preview the single known recipe, got %+v", implied)
	}
	expectMCPToolError(t, callMCPTool(t, connect(foreign), preparedBatchRepeatToolName, idArgs), apiError{Code: "prepared_batch_not_found"})

	mcpDebits := []mcpStockDebit{{LotID: result.Preview.Ingredients[0].LotID, QuantityMilli: result.Preview.Ingredients[0].QuantityMilli, QuantityUnit: result.Preview.Ingredients[0].QuantityUnit}}
	confirmArgs := map[string]any{"source_batch_id": source.ID, "confirmed": true, "ingredients": mcpDebits, "idempotency_key": "new-cook"}
	expectMCPToolUnavailable(t, stockClient, confirmPreparedBatchRepeatToolName, confirmArgs)
	cookingAllowed.Store(true)
	expectMCPToolUnavailable(t, connect("meals"), confirmPreparedBatchRepeatToolName, confirmArgs)
	expectMCPToolUnavailable(t, connect("meal-write"), confirmPreparedBatchRepeatToolName, confirmArgs)
	expectMCPToolUnavailable(t, connect(foreign), confirmPreparedBatchRepeatToolName, confirmArgs)
	confirmArgs["confirmed"] = false
	expectMCPToolError(t, callMCPTool(t, stockClient, confirmPreparedBatchRepeatToolName, confirmArgs),
		apiError{Code: "invalid_request", Field: "confirmed"})
	confirmArgs["confirmed"] = true
	confirmArgs["source_batch_id"] = foreignSource.ID
	expectMCPToolError(t, callMCPTool(t, stockClient, confirmPreparedBatchRepeatToolName, confirmArgs),
		apiError{Code: "prepared_batch_not_found"})
	confirmArgs["source_batch_id"] = source.ID
	confirmArgs["ingredients"] = []mcpStockDebit{{LotID: fresh.ID, QuantityMilli: "249000", QuantityUnit: "g"}}
	expectMCPToolError(t, callMCPTool(t, stockClient, confirmPreparedBatchRepeatToolName, confirmArgs),
		apiError{Code: "prepared_batch_plan_changed"})
	confirmArgs["ingredients"] = mcpDebits

	body, err := json.Marshal(nutrition.RepeatPreparedBatch{Ingredients: []nutrition.StockDebit{debit(fresh)}})
	if err != nil {
		t.Fatal(err)
	}
	expectUnauthorized(t, requestWithToken(ownerREST, "", http.MethodPost, repeatPath, "new-cook", string(body)))
	expectStockError(t, request(foreignREST, http.MethodPost, repeatPath, "new-cook", string(body)),
		http.StatusNotFound, "prepared_batch_not_found", "")

	another := lot(owner, product, "another-tvorog", qty/2)
	ambiguous := preview()
	if ambiguous.Ingredients[0].Status != "ambiguous" || ambiguous.Ingredients[0].LotID != "" {
		t.Fatalf("multiple eligible packages should require clarification: %+v", ambiguous)
	}
	expectStockError(t, request(ownerREST, http.MethodPost, repeatPath, "new-cook", string(body)),
		http.StatusConflict, "prepared_batch_plan_changed", "")
	expectMCPToolError(t, callMCPTool(t, stockClient, confirmPreparedBatchRepeatToolName, confirmArgs),
		apiError{Code: "prepared_batch_plan_changed"})
	expectStockBalance(t, ownerREST, fresh.ID, 300000)
	expectStockBalance(t, ownerREST, another.ID, qty/2)
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly)
	if _, err := store.SetStockLotExpiry(ctx, owner, another.ID, nutrition.SetStockLotExpiry{ExpiresOn: &yesterday}); err != nil {
		t.Fatal(err)
	}

	receipt := decodeStockMealTool[confirmedPreparedBatchRepeat](t, callMCPTool(t, stockClient, confirmPreparedBatchRepeatToolName, confirmArgs))
	if receipt.ID == source.ID || receipt.Name != dish || receipt.YieldGrams != nil ||
		receipt.RemainingFraction != (nutrition.PreparedBatchFraction{Numerator: 1, Denominator: 1}) || !reflect.DeepEqual(receipt.Ingredients, mcpDebits) {
		t.Fatalf("unexpected MCP receipt: %+v", receipt)
	}
	if repeated := decodeStockMealTool[confirmedPreparedBatchRepeat](t, callMCPTool(t, stockClient, confirmPreparedBatchRepeatToolName, confirmArgs)); !reflect.DeepEqual(repeated, receipt) {
		t.Fatalf("MCP retry changed receipt: %+v", repeated)
	}
	write := request(ownerREST, http.MethodPost, repeatPath, "new-cook", string(body))
	batch := decode[nutrition.PreparedBatch](t, write, http.StatusCreated)
	if batch.ID != receipt.ID || batch.Name != source.Name || batch.YieldGrams != nil ||
		batch.RemainingFraction != (nutrition.PreparedBatchFraction{Numerator: 1, Denominator: 1}) ||
		!reflect.DeepEqual(batch.Ingredients, []nutrition.StockDebit{debit(fresh)}) ||
		write.Header().Get("Location") != preparedBatchesPath+"/"+batch.ID {
		t.Fatalf("unexpected new batch: %+v, headers %v", batch, write.Header())
	}
	replay := request(ownerREST, http.MethodPost, repeatPath, "new-cook", string(body))
	if got := decode[nutrition.PreparedBatch](t, replay, http.StatusCreated); !reflect.DeepEqual(got, batch) ||
		replay.Header().Get("Location") != write.Header().Get("Location") {
		t.Fatalf("retry changed result: %+v, headers %v", got, replay.Header())
	}
	expectStockBalance(t, ownerREST, fresh.ID, 50000)
	expectStockBalance(t, ownerREST, oldLot.ID, 0)
	expectStockBalance(t, ownerREST, differentVariant.ID, 400000)
	expectStockBalance(t, ownerREST, another.ID, qty/2)
	afterSource := decode[nutrition.PreparedBatch](t, request(ownerREST, http.MethodGet, path, "", ""), http.StatusOK)
	if !reflect.DeepEqual(afterSource, original) || !reflect.DeepEqual(snapshot(), before) || !reflect.DeepEqual(summary(), beforeSummary) {
		t.Fatal("cooking changed the original batch or food records")
	}
	after := decode[[]nutrition.PreparedBatchSource](t, request(ownerREST, http.MethodGet, listPath, "", ""), http.StatusOK)
	if len(after) != 2 || after[0].ID != batch.ID || after[1].ID != source.ID {
		t.Fatalf("expected exactly one new preparation: %+v", after)
	}
	implied = decodeStockMealTool[preparedBatchRepeatResult](t, callMCPTool(t, stockClient, preparedBatchRepeatToolName, sameRecipe))
	if implied.Sources != nil || implied.Preview == nil || implied.Preview.Source.ID != batch.ID {
		t.Fatalf("explicit same recipe should reuse proven identical history: %+v", implied)
	}
	// A repeated confirmation does not count as another preparation.
	short := func() preparedBatchRepeatResult {
		t.Helper()
		return decodeStockMealTool[preparedBatchRepeatResult](t, callMCPTool(t, stockClient, preparedBatchRepeatToolName, nameArgs))
	}
	if got := short(); got.Preview != nil || got.Sources == nil || len(*got.Sources) != 2 {
		t.Fatalf("two preparations should still require a question: %+v", got)
	}
	if _, err := store.SetStockLotExpiry(ctx, owner, fresh.ID, nutrition.SetStockLotExpiry{ExpiresOn: &yesterday}); err != nil {
		t.Fatal(err)
	}
	thirdLot := lot(owner, product, "third-tvorog", qty)
	thirdPreview := decodeStockMealTool[preparedBatchRepeatResult](t, callMCPTool(t, stockClient, preparedBatchRepeatToolName, sameRecipe))
	if thirdPreview.Preview == nil || thirdPreview.Preview.Source.ID != batch.ID || len(thirdPreview.Preview.Ingredients) != 1 ||
		thirdPreview.Preview.Ingredients[0].LotID != thirdLot.ID || thirdPreview.Preview.Ingredients[0].Status != "matched" {
		t.Fatalf("explicit third preparation did not resolve: %+v", thirdPreview)
	}
	thirdArgs := map[string]any{"source_batch_id": batch.ID, "confirmed": true, "idempotency_key": "third-cook",
		"ingredients": []mcpStockDebit{{LotID: thirdLot.ID, QuantityMilli: "250000", QuantityUnit: "g"}}}
	third := decodeStockMealTool[confirmedPreparedBatchRepeat](t, callMCPTool(t, stockClient, confirmPreparedBatchRepeatToolName, thirdArgs))
	if repeated := decodeStockMealTool[confirmedPreparedBatchRepeat](t, callMCPTool(t, stockClient, confirmPreparedBatchRepeatToolName, thirdArgs)); !reflect.DeepEqual(repeated, third) {
		t.Fatalf("third confirmation retry changed receipt: %+v", repeated)
	}
	expectStockBalance(t, ownerREST, thirdLot.ID, 0)
	fourthLot := lot(owner, product, "fourth-tvorog", qty)
	familiar := short()
	if familiar.Sources != nil || familiar.Preview == nil || familiar.Preview.Source.ID != third.ID || len(familiar.Preview.Ingredients) != 1 ||
		familiar.Preview.Ingredients[0].LotID != fourthLot.ID || familiar.Preview.Ingredients[0].QuantityMilli != "250000" || familiar.Preview.Ingredients[0].Status != "matched" {
		t.Fatalf("short fourth request should preview a proven familiar recipe: %+v", familiar)
	}
	expectStockBalance(t, ownerREST, fourthLot.ID, qty)
	if got := decode[[]nutrition.PreparedBatchSource](t, request(ownerREST, http.MethodGet, listPath, "", ""), http.StatusOK); len(got) != 3 || got[0].ID != third.ID {
		t.Fatalf("preview should leave exactly three preparations: %+v", got)
	}
	fourthArgs := map[string]any{"source_batch_id": third.ID, "confirmed": true, "idempotency_key": "fourth-cook",
		"ingredients": []mcpStockDebit{{LotID: fourthLot.ID, QuantityMilli: "250000", QuantityUnit: "g"}}}
	fourth := decodeStockMealTool[confirmedPreparedBatchRepeat](t, callMCPTool(t, stockClient, confirmPreparedBatchRepeatToolName, fourthArgs))
	if repeated := decodeStockMealTool[confirmedPreparedBatchRepeat](t, callMCPTool(t, stockClient, confirmPreparedBatchRepeatToolName, fourthArgs)); !reflect.DeepEqual(repeated, fourth) {
		t.Fatalf("fourth confirmation retry changed receipt: %+v", repeated)
	}
	expectStockBalance(t, ownerREST, fourthLot.ID, 0)
	if !reflect.DeepEqual(snapshot(), before) || !reflect.DeepEqual(summary(), beforeSummary) {
		t.Fatal("familiar cooking changed food records")
	}
	decode[nutrition.PreparedBatch](t, request(ownerREST, http.MethodPost, preparedBatchesPath, "different-cook",
		preparedBatchBody(t, dish, nil, debit(differentVariant))), http.StatusCreated)
	if got := short(); got.Preview != nil || got.Sources == nil || len(*got.Sources) != 5 {
		t.Fatalf("different variant must require source clarification: %+v", got)
	}
	if got := decodeStockMealTool[preparedBatchRepeatResult](t, callMCPTool(t, stockClient, preparedBatchRepeatToolName, sameRecipe)); got.Preview != nil || got.Sources == nil {
		t.Fatalf("explicit repeat must not choose when recipes differ: %+v", got)
	}
	cookingAllowed.Store(false)
	expectMCPToolUnavailable(t, stockClient, confirmPreparedBatchRepeatToolName, confirmArgs)
	readAfterRevocation := decodeStockMealTool[preparedBatchRepeatResult](t, callMCPTool(t, stockClient, preparedBatchRepeatToolName, nameArgs))
	if readAfterRevocation.Sources == nil || len(*readAfterRevocation.Sources) != 5 {
		t.Fatalf("removing permission to cook should leave preview available: %+v", readAfterRevocation)
	}
	if _, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeRead}); err != nil {
		t.Fatal(err)
	}
	expectMCPToolUnavailable(t, connect(owner), preparedBatchRepeatToolName, nameArgs)
}
