package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"lately/internal/nutrition"
)

const (
	purchaseCatalogRetryDelay = 4 * time.Minute
	purchaseCatalogSourceURL  = "https://example.test/catalog/yogurt-130g"
)

type purchaseRetryCatalog struct {
	calls []nutrition.ProductIdentity
}

func (*purchaseRetryCatalog) Name() string { return "open_food_facts" }

func (*purchaseRetryCatalog) SupportedNutrients() []string {
	return []string{"energy", "protein", "fat", "carbohydrate"}
}

func (catalog *purchaseRetryCatalog) Lookup(_ context.Context, identity nutrition.ProductIdentity) (nutrition.ExternalNutrientResult, error) {
	catalog.calls = append(catalog.calls, identity)
	if len(catalog.calls) == 1 {
		return nutrition.ExternalNutrientResult{}, &nutrition.TemporaryNutrientSourceError{RetryAfter: purchaseCatalogRetryDelay}
	}
	return nutrition.ExternalNutrientResult{
		Status: "found", SourceURL: purchaseCatalogSourceURL,
		Nutrients: []nutrition.ExternalNutrientCandidate{
			{NutrientCode: "energy", AmountMilli: 63_125, Unit: "kcal", BasisMilli: 100_000, BasisUnit: "g"},
			{NutrientCode: "protein", AmountMilli: 15_500, Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
			{NutrientCode: "fat", AmountMilli: 0, Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
		},
	}, nil
}

func TestManualPurchaseResumesNutrientSearchWithoutReplacingConfirmedValues(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	ctx := t.Context()
	encode := func(value any) string {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}

	const name = "Тестовый натуральный йогурт"
	variant130 := nutrition.ProductVariant{Brand: "Тестовая марка", Name: name, PackageQuantityMilli: 130_000, PackageUnit: "g"}
	identity := nutrition.ProductIdentity{GTIN: "036000291452", Variant: &variant130}
	createCard := func(identity nutrition.ProductIdentity) nutrition.Product {
		t.Helper()
		return decode[nutrition.Product](t, request(handler, http.MethodPost, "/v1/products", "",
			encode(nutrition.CreateProduct{Name: name, Identity: &identity})), http.StatusCreated)
	}
	product := createCard(identity)
	variant260 := variant130
	variant260.PackageQuantityMilli = 260_000
	larger := createCard(nutrition.ProductIdentity{GTIN: "4006381333931", Variant: &variant260})
	wantIdentity := nutrition.ProductIdentity{GTIN: "00036000291452", Variant: &variant130}
	if product.ID == "" || larger.ID == "" || product.ID == larger.ID || !reflect.DeepEqual(product.Identity, &wantIdentity) {
		t.Fatalf("the exact 130 g package was not saved separately: product=%+v larger=%+v", product, larger)
	}

	productPath := "/v1/products/" + product.ID
	composition := decode[productCompositionResponse](t, request(handler, http.MethodPost, productPath+"/composition-versions",
		"purchase-protein-confirmation", `{"source_url":"https://example.test/confirmed-130g",
			"nutrients":[{"nutrient_code":"protein","amount_milli":0,"unit":"g","basis_milli":100000,"basis_unit":"g"}]}`), http.StatusCreated)
	searchPath := productPath + "/nutrient-search"
	expectStockError(t, request(handler, http.MethodGet, searchPath, "", ""), http.StatusNotFound, "nutrient_search_not_found", "")

	const purchasePath = "/v1/inventory/lots/manual"
	const operation = "purchase-130g-without-receipt"
	purchaseBody := encode(nutrition.CreateManualStockLot{
		Product:     &nutrition.CreateProduct{Name: name, Identity: &identity},
		PurchasedAt: time.Now().UTC().Add(-time.Hour), QuantityMilli: 2_000, QuantityUnit: "piece",
	})
	firstPurchase := request(handler, http.MethodPost, purchasePath, operation, purchaseBody)
	lot := decode[nutrition.StockLot](t, firstPurchase, http.StatusCreated)
	if lot.ID == "" || firstPurchase.Header().Get("Location") != lotsPath+"/"+lot.ID || lot.ManualPurchase == nil ||
		lot.ManualPurchase.ProductID != product.ID || lot.ReceivedQuantityMilli != 2_000 || lot.RemainingQuantityMilli != 2_000 ||
		lot.QuantityUnit != "piece" {
		t.Fatalf("purchase did not create an arrival for the existing 130 g card: %+v", lot)
	}
	readSearch := func() nutrition.NutrientSearch {
		t.Helper()
		return decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, searchPath, "", ""), http.StatusOK)
	}
	replayPurchase := func() {
		t.Helper()
		response := request(handler, http.MethodPost, purchasePath, operation, purchaseBody)
		if replay := decode[nutrition.StockLot](t, response, http.StatusOK); !reflect.DeepEqual(replay, lot) ||
			response.Header().Get("Location") != lotsPath+"/"+lot.ID {
			t.Fatalf("purchase replay did not return the original lot: %+v", replay)
		}
	}
	queued := readSearch()
	if queued.ID == "" || queued.ProductID != product.ID || queued.Status != "queued" ||
		queued.Priority || queued.ExternalResult != nil || queued.NextAttemptAt != nil {
		t.Fatalf("purchase did not queue an ordinary search automatically: %+v", queued)
	}

	catalog := &purchaseRetryCatalog{}
	if processed, err := store.ProcessNextExternalNutrientSearch(ctx, catalog); err != nil || !processed {
		t.Fatalf("first worker pass: processed=%v error=%v", processed, err)
	}
	waiting := readSearch()
	if waiting.ID != queued.ID || waiting.Status != "found" || waiting.CompositionVersionID == nil ||
		*waiting.CompositionVersionID != composition.ID || waiting.ExternalResult == nil ||
		waiting.ExternalResult.Source != catalog.Name() || waiting.ExternalResult.Status != "unavailable" ||
		waiting.NextAttemptAt == nil || waiting.NextAttemptAt.Before(queued.UpdatedAt.Add(purchaseCatalogRetryDelay)) ||
		waiting.NextAttemptAt.After(waiting.UpdatedAt.Add(purchaseCatalogRetryDelay)) ||
		!reflect.DeepEqual(waiting.MissingNutrientCodes, []string{"carbohydrate", "energy", "fat"}) {
		t.Fatalf("unexpected state before retry: %+v", waiting)
	}
	replayPurchase()
	if recorded := readSearch(); !reflect.DeepEqual(recorded, waiting) {
		t.Fatalf("purchase replay changed the queued retry: before=%+v after=%+v", waiting, recorded)
	}
	if processed, err := store.ProcessNextExternalNutrientSearch(ctx, catalog); err != nil || processed || len(catalog.calls) != 1 {
		t.Fatalf("worker retried before the deadline: calls=%d processed=%v error=%v", len(catalog.calls), processed, err)
	}

	moved, err := pool.Exec(ctx, `WITH provider AS (
		UPDATE product_nutrient_search_source_attempts SET next_attempt_at=statement_timestamp()-interval '1 second'
		WHERE search_id=$1 AND source=$2 AND next_attempt_at IS NOT NULL RETURNING search_id
	)
	UPDATE product_nutrient_searches AS job SET next_attempt_at=statement_timestamp()-interval '1 second'
	FROM provider WHERE job.id=provider.search_id AND job.next_attempt_at IS NOT NULL`, waiting.ID, catalog.Name())
	if err != nil || moved.RowsAffected() != 1 {
		t.Fatalf("test did not advance both persisted retry deadlines: affected=%d error=%v", moved.RowsAffected(), err)
	}
	restarted := nutrition.NewStore(pool)
	if processed, err := restarted.ProcessNextExternalNutrientSearch(ctx, catalog); err != nil || !processed {
		t.Fatalf("worker pass after restart: processed=%v error=%v", processed, err)
	}
	if !reflect.DeepEqual(catalog.calls, []nutrition.ProductIdentity{wantIdentity, wantIdentity}) {
		t.Fatalf("the provider did not receive the same canonical 130 g identity twice: %+v", catalog.calls)
	}

	resolved := readSearch()
	want := nutrition.ExternalNutrientResult{
		Source: catalog.Name(), Status: "found", SourceURL: purchaseCatalogSourceURL,
		Nutrients: []nutrition.ExternalNutrientCandidate{
			{NutrientCode: "energy", AmountMilli: 63_125, Unit: "kcal", BasisMilli: 100_000, BasisUnit: "g"},
			{NutrientCode: "fat", AmountMilli: 0, Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
		},
	}
	if resolved.ID != waiting.ID || resolved.ProductID != product.ID || resolved.Status != "found" || resolved.NextAttemptAt != nil ||
		resolved.CompositionVersionID == nil || *resolved.CompositionVersionID != composition.ID ||
		!reflect.DeepEqual(resolved.ExternalResult, &want) || !reflect.DeepEqual(resolved.MissingNutrientCodes, []string{"carbohydrate"}) {
		t.Fatalf("partial candidates replaced known values or filled an unknown: %+v", resolved)
	}
	replayPurchase()
	if recorded := readSearch(); !reflect.DeepEqual(recorded, resolved) {
		t.Fatalf("purchase replay changed the resolved search: %+v", recorded)
	}
	if processed, err := restarted.ProcessNextExternalNutrientSearch(ctx, catalog); err != nil || processed || len(catalog.calls) != 2 {
		t.Fatalf("completed search was queued again: calls=%d processed=%v error=%v", len(catalog.calls), processed, err)
	}
	expectStockError(t, request(handler, http.MethodGet, "/v1/products/"+larger.ID+"/nutrient-search", "", ""),
		http.StatusNotFound, "nutrient_search_not_found", "")
	expectStockError(t, request(other, http.MethodGet, searchPath, "", ""), http.StatusNotFound, "nutrient_search_not_found", "")

	confirmed := decode[productCompositionResponse](t, request(handler, http.MethodGet, productPath+"/composition-versions/"+composition.ID,
		"", ""), http.StatusOK)
	if !reflect.DeepEqual(confirmed, composition) || len(confirmed.Nutrients) != 1 || confirmed.Nutrients[0].AmountMilli == nil ||
		*confirmed.Nutrients[0].AmountMilli != 0 {
		t.Fatalf("provider changed the original confirmed protein: before=%+v after=%+v", composition, confirmed)
	}
	var persisted nutrition.ExternalNutrientResult
	var attemptAt *time.Time
	var retries, lots, jobs, attempts, versions int
	err = pool.QueryRow(ctx, `SELECT a.result, a.next_attempt_at, a.automatic_retry_count,
		(SELECT count(*) FROM inventory_lots WHERE account_id=$1),
		(SELECT count(*) FROM product_nutrient_searches WHERE account_id=$1),
		(SELECT count(*) FROM product_nutrient_search_source_attempts WHERE search_id=$2),
		(SELECT count(*) FROM food_product_composition_versions WHERE account_id=$1)
		FROM product_nutrient_search_source_attempts a WHERE a.search_id=$2 AND a.source=$3`,
		owner, queued.ID, catalog.Name()).Scan(&persisted, &attemptAt, &retries, &lots, &jobs, &attempts, &versions)
	if err != nil || !reflect.DeepEqual(persisted, want) || attemptAt != nil || retries != 1 ||
		lots != 1 || jobs != 1 || attempts != 1 || versions != 1 {
		t.Fatalf("persisted purchase/retry changed: result=%+v deadline=%v retries=%d lots=%d jobs=%d attempts=%d versions=%d error=%v",
			persisted, attemptAt, retries, lots, jobs, attempts, versions, err)
	}
}
