package httpapi

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"lately/internal/nutrition"
)

type retryCatalogFixture struct {
	catalogNutrientFixture
	unavailable bool
}

func (*retryCatalogFixture) SupportedNutrients() []string {
	return []string{"iron", "protein", "fiber"}
}

func (fixture *retryCatalogFixture) Lookup(ctx context.Context, identity nutrition.ProductIdentity) (nutrition.ExternalNutrientResult, error) {
	if fixture.unavailable {
		return nutrition.ExternalNutrientResult{}, &nutrition.TemporaryNutrientSourceError{
			Err: errors.New("test catalog temporary failure"), RetryAfter: 4 * time.Minute,
		}
	}
	return fixture.catalogNutrientFixture.Lookup(ctx, identity)
}

func TestNutrientSearchHTTPShowsRetryTimeAndRemainingGaps(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	fixture := &retryCatalogFixture{unavailable: true}
	handler := NewHandlerWithNutrientSource(store, testSessions{account: owner}, fixture)
	ctx := t.Context()
	identity := &nutrition.ProductIdentity{GTIN: "4006381333931", Variant: &nutrition.ProductVariant{
		Brand: "Тестовый бренд", Name: "Йогурт", PackageQuantityMilli: 130_000, PackageUnit: "g",
	}}
	product, err := store.CreateProductCard(ctx, owner, nutrition.CreateProduct{Name: identity.Variant.Name, Identity: identity})
	if err != nil {
		t.Fatal(err)
	}
	composition, err := store.RecordProductComposition(ctx, owner, product.ID, nutrition.ProductCompositionInput{
		SourceURL: "https://example.test/confirmed",
		Nutrients: []nutrition.ProductNutrientInput{{
			NutrientCode: "protein", Unit: "g", AmountMilli: new(int64(0)), BasisUnit: "g", BasisMilli: 100_000,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/products/" + product.ID + "/nutrient-search"
	queued := decode[nutrition.NutrientSearch](t, request(handler, http.MethodPost, path, "", ""), http.StatusOK)
	if queued.ID == "" || queued.Status != "queued" {
		t.Fatalf("unexpected fresh job: %+v", queued)
	}
	startedAt := time.Now()
	if processed, err := store.ProcessNextExternalNutrientSearch(ctx, fixture); err != nil || !processed {
		t.Fatalf("first attempt: %t, %v", processed, err)
	}
	waiting := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if waiting.ID != queued.ID || waiting.Status != "found" || waiting.CompositionVersionID == nil || *waiting.CompositionVersionID != composition.ID ||
		waiting.ExternalResult == nil || waiting.ExternalResult.Status != "unavailable" || waiting.NextAttemptAt == nil ||
		waiting.NextAttemptAt.Before(startedAt.Add(4*time.Minute-time.Second)) || !reflect.DeepEqual(waiting.MissingNutrientCodes, []string{"fiber", "iron"}) {
		t.Fatalf("unexpected pending retry: %+v", waiting)
	}
	prioritized := decode[nutrition.NutrientSearch](t, request(handler, http.MethodPost, path, "", ""), http.StatusOK)
	if prioritized.ID != waiting.ID || !prioritized.Priority || prioritized.NextAttemptAt == nil || !prioritized.NextAttemptAt.Equal(*waiting.NextAttemptAt) {
		t.Fatalf("manual priority changed due time: %+v", prioritized)
	}
	if processed, err := store.ProcessNextExternalNutrientSearch(ctx, fixture); err != nil || processed {
		t.Fatalf("attempt before due time: %t, %v", processed, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE product_nutrient_searches SET next_attempt_at=statement_timestamp()-interval '1 second'
		WHERE account_id=$1 AND product_id=$2`, owner, product.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE product_nutrient_search_source_attempts SET next_attempt_at=statement_timestamp()-interval '1 second'
		WHERE search_id=$1 AND source='open_food_facts'`, queued.ID); err != nil {
		t.Fatal(err)
	}
	fixture.unavailable = false
	if processed, err := store.ProcessNextExternalNutrientSearch(ctx, fixture); err != nil || !processed {
		t.Fatalf("second attempt: %t, %v", processed, err)
	}
	resolved := decode[nutrition.NutrientSearch](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if resolved.ID != waiting.ID || resolved.NextAttemptAt != nil || resolved.ExternalResult == nil || resolved.ExternalResult.Status != "found" ||
		!reflect.DeepEqual(resolved.MissingNutrientCodes, []string{"iron"}) {
		t.Fatalf("unexpected result after retry: %+v", resolved)
	}
}
