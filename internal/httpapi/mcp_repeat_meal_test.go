package httpapi

import (
	"fmt"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func TestRepeatMealThroughOAuthMCP(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	ctx := t.Context()
	const (
		resource   = "https://mcp.example.test/mcp"
		issuer     = "https://auth.example.test/realms/pilot"
		foreign    = "other-account"
		sourceDate = "2025-02-02"
		targetDate = "2025-02-03"
		listTool   = "list_meals_for_date"
		repeatTool = "repeat_meal"
	)
	grants := mcpauth.NewGrantStore(pool)
	verifier := oauthReadTestVerifier{}
	bothScopes := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite}
	addGrant := func(account string) mcpauth.GrantBinding {
		t.Helper()
		binding := mcpauth.GrantBinding{Issuer: issuer, Subject: account, ClientID: account + "-repeat-meal", Resource: resource}
		if _, err := pool.Exec(ctx, "INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$2)", issuer, account); err != nil {
			t.Fatal(err)
		}
		if _, err := grants.Set(ctx, account, binding, bothScopes); err != nil {
			t.Fatal(err)
		}
		verifier[account] = mcpauth.Principal{Issuer: issuer, Subject: account, ClientID: binding.ClientID, Scopes: bothScopes}
		return binding
	}
	binding := addGrant(owner)
	addGrant(foreign)
	for token, scope := range map[string]string{"read-only": mcpauth.ScopeRead, "write-only": mcpauth.ScopeWrite} {
		principal := verifier[owner]
		principal.Scopes = []string{scope}
		verifier[token] = principal
	}
	handler, err := NewOAuthMCPHandler(store, resource, issuer, verifier, grants)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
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
	client, readOnly, writeOnly, otherClient := connect(owner), connect("read-only"), connect("write-only"), connect(foreign)
	product, err := store.CreateProduct(ctx, owner, "Тестовый творог")
	if err != nil {
		t.Fatal(err)
	}
	confirmComposition := func(key string, proteinMilli int64) string {
		t.Helper()
		version, err := store.ConfirmProductComposition(ctx, owner, product.ID, key, nutrition.ProductCompositionInput{
			SourceURL: "https://fixture.example.test/labels/" + key,
			Nutrients: []nutrition.ProductNutrientInput{{
				NutrientCode: "protein", Unit: "g", BasisMilli: 100000, BasisUnit: "g", AmountMilli: &proteinMilli,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return version.ID
	}
	makeMeal := func(account, key string, input nutrition.CreateMeal) nutrition.Meal {
		t.Helper()
		meal, err := store.Create(ctx, account, key, input)
		if err != nil {
			t.Fatal(err)
		}
		return meal
	}

	oldVersion := confirmComposition("old-package", 12000)
	consumedAt := time.Date(2025, time.February, 2, 8, 0, 0, 0, time.UTC)
	lot, created, err := store.ReceiveManualStockLot(ctx, owner, "curd-lot", nutrition.CreateManualStockLot{
		ProductID: product.ID, PurchasedAt: consumedAt.Add(-time.Hour), QuantityMilli: 2000, QuantityUnit: "piece",
	})
	if err != nil || !created {
		t.Fatalf("create test lot: %+v, %v", lot, err)
	}
	debit := nutrition.StockDebit{LotID: lot.ID, QuantityMilli: 1000, QuantityUnit: "piece"}
	source, err := store.CreateStockMeal(ctx, owner, "yesterday-curd", nutrition.CreateMeal{
		Name: product.Name, Date: sourceDate, ConsumedAt: &consumedAt, Grams: 100, ProductID: &product.ID,
		StockDebit: &debit, VoiceTranscript: new("Синтетическая расшифровка"),
	})
	if err != nil {
		t.Fatal(err)
	}
	other := makeMeal(owner, "yesterday-oats", nutrition.CreateMeal{
		Name: "Тестовая овсянка", Date: sourceDate, Grams: 180, ProteinMgPer100g: new(2000),
	})
	otherAccountMeal := makeMeal(foreign, "foreign-breakfast", nutrition.CreateMeal{Name: "Тестовый хлеб", Date: sourceDate, Grams: 50})
	newerVersion := confirmComposition("new-package", 24000)
	newerMeal := makeMeal(owner, "different-day-version", nutrition.CreateMeal{Name: product.Name, Date: targetDate, Grams: 100, ProductID: &product.ID})
	if source.CompositionVersionID == nil || *source.CompositionVersionID != oldVersion ||
		newerMeal.CompositionVersionID == nil || *newerMeal.CompositionVersionID != newerVersion ||
		newerMeal.ProteinMgPer100g == nil || *newerMeal.ProteinMgPer100g != 24000 {
		t.Fatalf("fixture needs a pinned older composition and a newer current version: %+v, %+v", source, newerMeal)
	}

	type candidate struct {
		MealID     string     `json:"meal_id"`
		Name       string     `json:"name"`
		Grams      int        `json:"grams"`
		Revision   int64      `json:"revision"`
		RecordedAt time.Time  `json:"recorded_at"`
		ConsumedAt *time.Time `json:"consumed_at"`
	}
	type listResult struct {
		Date      string      `json:"date"`
		Meals     []candidate `json:"meals"`
		Truncated bool        `json:"truncated"`
	}
	list := func(c *mcp.ClientSession, date string) listResult {
		t.Helper()
		return decodeStockMealTool[listResult](t, callMCPTool(t, c, listTool, map[string]any{"date": date}))
	}
	repeat := func(c *mcp.ClientSession, args map[string]any) nutrition.Meal {
		t.Helper()
		return decodeStockMealTool[nutrition.Meal](t, callMCPTool(t, c, repeatTool, args))
	}
	expectRepeatError := func(c *mcp.ClientSession, args map[string]any, expected apiError) {
		t.Helper()
		expectMCPToolError(t, callMCPTool(t, c, repeatTool, args), expected)
	}

	wantCandidate := func(meal nutrition.Meal) candidate {
		return candidate{MealID: meal.ID, Name: meal.Name, Grams: meal.Grams, Revision: meal.Revision, RecordedAt: meal.RecordedAt, ConsumedAt: meal.ConsumedAt}
	}
	before, err := store.Snapshot(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	wantCandidates := []candidate{wantCandidate(source), wantCandidate(other)}
	sort.Slice(wantCandidates, func(i, j int) bool {
		if wantCandidates[i].RecordedAt.Equal(wantCandidates[j].RecordedAt) {
			return wantCandidates[i].MealID < wantCandidates[j].MealID
		}
		return wantCandidates[i].RecordedAt.Before(wantCandidates[j].RecordedAt)
	})
	if got := list(readOnly, sourceDate); got.Date != sourceDate || got.Truncated || !reflect.DeepEqual(got.Meals, wantCandidates) {
		t.Fatalf("unexpected day candidates: %+v, want %+v", got, wantCandidates)
	}
	if got := list(otherClient, sourceDate); !reflect.DeepEqual(got.Meals, []candidate{wantCandidate(otherAccountMeal)}) {
		t.Fatalf("foreign account received unexpected candidates: %+v", got)
	}
	if got := list(readOnly, "2025-02-04"); got.Date != "2025-02-04" || len(got.Meals) != 0 || got.Truncated {
		t.Fatalf("unexpected empty date result: %+v", got)
	}
	expectMCPToolUnavailable(t, writeOnly, listTool, map[string]any{"date": sourceDate})
	expectMCPToolError(t, callMCPTool(t, client, listTool, map[string]any{"date": "2025-02-29"}), apiError{Code: "invalid_request", Field: "date"})

	args := map[string]any{
		"source_meal_id": strings.ToUpper(source.ID), "source_revision": source.Revision,
		"date": targetDate, "grams": 150, "idempotency_key": "repeat-confirmed-curd",
	}
	expectMCPToolUnavailable(t, readOnly, repeatTool, args)
	expectMCPToolUnavailable(t, writeOnly, repeatTool, args)
	expectRepeatError(otherClient, args, apiError{Code: "meal_not_found"})
	repeated := repeat(client, args)
	if repeated.ID == "" || repeated.ID == source.ID || repeated.Name != source.Name || repeated.Date != targetDate ||
		!repeated.RecordedAt.After(source.RecordedAt) || repeated.ConsumedAt != nil || repeated.Grams != 150 || repeated.Revision != 1 ||
		!reflect.DeepEqual(repeated.ProductID, source.ProductID) || !reflect.DeepEqual(repeated.CompositionVersionID, source.CompositionVersionID) ||
		repeated.ProteinMgPer100g == nil || *repeated.ProteinMgPer100g != 12000 || repeated.ProteinMg == nil || *repeated.ProteinMg != 18000 {
		t.Fatalf("repeat has unexpected contents: %+v", repeated)
	}
	if stored, err := store.Meal(ctx, owner, repeated.ID); err != nil || !reflect.DeepEqual(stored, repeated) {
		t.Fatalf("stored meal differs from the tool response: %+v, %v", stored, err)
	}
	if unchanged, err := store.Meal(ctx, owner, source.ID); err != nil || !reflect.DeepEqual(unchanged, source) {
		t.Fatalf("source meal changed after repeat: %+v, %v", unchanged, err)
	}
	sourceStock, err := store.MealStockDebit(ctx, owner, source.ID)
	if err != nil || sourceStock.Status != "completed" || sourceStock.Debit == nil || *sourceStock.Debit != debit {
		t.Fatalf("source stock debit changed: %+v, %v", sourceStock, err)
	}
	if got, err := store.MealStockDebit(ctx, owner, repeated.ID); err != nil || got.Status != "not_requested" || got.Debit != nil {
		t.Fatalf("repeat inherited a stock debit: %+v, %v", got, err)
	}
	rest := NewHandler(store, testSessions{account: owner})
	expectStockBalance(t, rest, lot.ID, 1000)
	var transcript *string
	if err := pool.QueryRow(ctx, "SELECT voice_transcript FROM meals WHERE account_id=$1 AND id=$2", owner, repeated.ID).Scan(&transcript); err != nil || transcript != nil {
		t.Fatalf("repeat inherited a transcript: %v, %v", transcript, err)
	}

	canonicalReplay := copyMCPArguments(args)
	canonicalReplay["source_meal_id"] = source.ID
	if got := repeat(client, canonicalReplay); !reflect.DeepEqual(got, repeated) {
		t.Fatalf("same key returned a different meal: %+v", got)
	}
	changed := copyMCPArguments(args)
	changed["grams"] = 160
	expectRepeatError(client, changed, apiError{Code: "operation_id_reused"})
	if after, err := store.Snapshot(ctx, owner); err != nil || after.Cursor != before.Cursor+1 || len(after.Meals) != len(before.Meals)+1 {
		t.Fatalf("expected one new meal and one event: %+v, %v", after, err)
	}

	updatedSource, err := store.Correct(ctx, owner, "adjust-source-after-repeat", source.ID, nutrition.CorrectPortion{Revision: source.Revision, Grams: 120})
	if err != nil {
		t.Fatal(err)
	}
	stale := copyMCPArguments(args)
	stale["idempotency_key"] = "repeat-stale-source"
	expectRepeatError(client, stale, apiError{Code: "revision_conflict", Current: &updatedSource})
	if err := store.Delete(ctx, owner, "hide-source-after-repeat", source.ID, updatedSource.Revision); err != nil {
		t.Fatal(err)
	}
	expectRepeatError(client, stale, apiError{Code: "meal_not_found"})
	if got := repeat(client, canonicalReplay); !reflect.DeepEqual(got, repeated) {
		t.Fatalf("receipt changed after the source was hidden: %+v", got)
	}
	if got := list(client, sourceDate); !reflect.DeepEqual(got.Meals, []candidate{wantCandidate(other)}) {
		t.Fatalf("hidden source remained a candidate: %+v", got)
	}
	expectStockBalance(t, rest, lot.ID, 2000)
	if after, err := store.Snapshot(ctx, owner); err != nil || after.Cursor != before.Cursor+3 || len(after.Meals) != len(before.Meals) {
		t.Fatalf("expected only the new meal, source correction and deletion events: %+v, %v", after, err)
	}

	const busyDate, candidateLimit = "2025-02-05", 20
	var mealIDs []string
	for i := 0; i <= candidateLimit; i++ {
		meal := makeMeal(owner, fmt.Sprintf("busy-day-%d", i), nutrition.CreateMeal{Name: "Тестовая порция", Date: busyDate, Grams: 100})
		mealIDs = append(mealIDs, meal.ID)
	}
	// Give every candidate the same recorded time to exercise the UUID tiebreaker.
	if _, err := pool.Exec(ctx, "UPDATE meals SET recorded_at=$3 WHERE account_id=$1 AND event_date=$2::text::date", owner, busyDate, consumedAt); err != nil {
		t.Fatal(err)
	}
	sort.Strings(mealIDs)
	capped := list(client, busyDate)
	if !capped.Truncated || len(capped.Meals) != candidateLimit {
		t.Fatalf("expected a capped list and truncation: %+v", capped)
	}
	for i, meal := range capped.Meals {
		if meal.MealID != mealIDs[i] {
			t.Fatalf("candidate %d = %s, want %s", i, meal.MealID, mealIDs[i])
		}
	}

	if _, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeRead}); err != nil {
		t.Fatal(err)
	}
	expectMCPToolUnavailable(t, client, repeatTool, args)
	if got := list(client, sourceDate); len(got.Meals) != 1 || got.Meals[0].MealID != other.ID {
		t.Fatalf("reading should remain available after write was removed: %+v", got)
	}
}
