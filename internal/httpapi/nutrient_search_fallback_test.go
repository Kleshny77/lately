package httpapi

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	"lately/internal/nutrition"
)

type usdaCatalogFixture struct {
	calls int
}

func (*usdaCatalogFixture) Name() string { return "usda_food_data_central" }

func (*usdaCatalogFixture) SupportedNutrients() []string { return []string{"iron"} }

func (fixture *usdaCatalogFixture) Lookup(_ context.Context, _ nutrition.ProductIdentity) (nutrition.ExternalNutrientResult, error) {
	fixture.calls++
	return nutrition.ExternalNutrientResult{
		Status:    "found",
		SourceURL: "https://fdc.nal.usda.gov/food-details/123/nutrients",
		Nutrients: []nutrition.ExternalNutrientCandidate{{
			NutrientCode: "iron", AmountMilli: 1_200, Unit: "mg", BasisMilli: 100_000, BasisUnit: "g",
		}},
	}, nil
}

func TestNutrientSearchHTTPReturnsFallbackWhilePrimaryWaits(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	primary := &retryCatalogFixture{unavailable: true}
	fallback := &usdaCatalogFixture{}
	handler := NewHandlerWithNutrientSource(store, testSessions{account: owner}, primary, fallback)
	ctx := t.Context()
	identity := &nutrition.ProductIdentity{GTIN: "4006381333931", Variant: &nutrition.ProductVariant{
		Brand: "Тестовый бренд", Name: "Йогурт", PackageQuantityMilli: 130_000, PackageUnit: "g",
	}}
	product, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{Name: identity.Variant.Name, Identity: identity})
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/products/" + product.ID + "/nutrient-search"
	queued := decode[nutrition.NutrientSearch](t, request(handler, http.MethodPost, path, "", ""), http.StatusOK)
	if processed, err := store.ProcessNextExternalNutrientSearch(ctx, primary, fallback); err != nil || !processed {
		t.Fatalf("first attempt: %t, %v", processed, err)
	}
	waiting := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if waiting.ID != queued.ID || waiting.Status != "found" || waiting.ExternalResult == nil || waiting.ExternalResult.Status != "unavailable" ||
		waiting.NextAttemptAt == nil || !reflect.DeepEqual(waiting.MissingNutrientCodes, []string{"fiber", "protein"}) {
		t.Fatalf("unexpected state after primary failed: %+v", waiting)
	}
	if len(waiting.ExternalResults) != 2 || waiting.ExternalResults[0].Source != primary.Name() ||
		waiting.ExternalResults[1].Source != fallback.Name() || fallback.calls != 1 ||
		len(waiting.ExternalResults[1].Nutrients) != 1 || waiting.ExternalResults[1].Nutrients[0].NutrientCode != "iron" {
		t.Fatalf("unexpected catalog results: %+v", waiting.ExternalResults)
	}
	prioritized := decode[nutrition.NutrientSearch](t, request(handler, http.MethodPost, path, "", ""), http.StatusOK)
	if prioritized.NextAttemptAt == nil || !prioritized.NextAttemptAt.Equal(*waiting.NextAttemptAt) ||
		!reflect.DeepEqual(prioritized.ExternalResults, waiting.ExternalResults) {
		t.Fatalf("manual prioritization changed the available results or deadline: %+v", prioritized)
	}

	if _, err := pool.Exec(ctx, `UPDATE product_nutrient_search_source_attempts SET next_attempt_at=statement_timestamp()-interval '1 second'
		WHERE search_id=$1 AND source='open_food_facts'`, queued.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE product_nutrient_searches SET next_attempt_at=statement_timestamp()-interval '1 second'
		WHERE id=$1`, queued.ID); err != nil {
		t.Fatal(err)
	}
	primary.unavailable = false
	if processed, err := nutrition.NewStore(pool).ProcessNextExternalNutrientSearch(ctx, primary, fallback); err != nil || !processed {
		t.Fatalf("attempt after restart: %t, %v", processed, err)
	}
	resolved := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if resolved.ID != queued.ID || resolved.NextAttemptAt != nil || resolved.ExternalResult == nil || resolved.ExternalResult.Status != "found" ||
		!reflect.DeepEqual(resolved.MissingNutrientCodes, []string{"protein"}) || len(resolved.ExternalResults) != 2 ||
		!reflect.DeepEqual(resolved.ExternalResults[1], waiting.ExternalResults[1]) || fallback.calls != 1 {
		t.Fatalf("unexpected catalog results after recovery: %+v", resolved)
	}
}
