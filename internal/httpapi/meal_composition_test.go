package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"lately/internal/nutrition"
)

func TestMealFromComposition(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	ctx := t.Context()
	product, err := store.CreateProduct(ctx, owner, "Тестовый йогурт")
	if err != nil {
		t.Fatal(err)
	}
	recordVersion := func(protein int64) nutrition.ProductComposition {
		t.Helper()
		version, err := store.RecordProductComposition(ctx, owner, product.ID, nutrition.ProductCompositionInput{
			SourceURL: "https://example.test/yogurt",
			Nutrients: []nutrition.ProductNutrientInput{{
				NutrientCode: "protein", AmountMilli: &protein, Unit: "g", BasisUnit: "g", BasisMilli: 100_000,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return version
	}
	version := recordVersion(12_000)
	body := fmt.Sprintf(`{"name":"Тестовый йогурт","date":"2026-11-24","grams":150,"composition_version_id":%q}`, strings.ToUpper(version.ID))
	created := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "create-yogurt", body), http.StatusCreated)
	assertProtein := func(meal nutrition.Meal, want int) {
		t.Helper()
		if meal.CompositionVersionID == nil || *meal.CompositionVersionID != version.ID || meal.ProteinMg == nil || *meal.ProteinMg != want {
			t.Fatalf("meal = %+v, want version %s and %d mg protein", meal, version.ID, want)
		}
	}
	assertDay := func(want int64) {
		t.Helper()
		summary := decode[nutrition.Summary](t, request(handler, http.MethodGet, date, "", ""), http.StatusOK)
		if summary.MealCount != 1 || summary.ProteinCount != 1 || summary.KnownProtein == nil || *summary.KnownProtein != want {
			t.Fatalf("day = %+v, want a single meal with %d mg protein", summary, want)
		}
	}
	assertProtein(created, 18_000)
	assertDay(18_000)
	otherVersion := recordVersion(13_000)
	path := "/v1/meals/" + created.ID
	assertProtein(decode[nutrition.Meal](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK), 18_000)
	assertDay(18_000)
	if got := decode[apiError](t, request(handler, http.MethodPost, "/v1/meals", "create-yogurt",
		strings.Replace(body, strings.ToUpper(version.ID), otherVersion.ID, 1)), http.StatusConflict); got.Code != "operation_id_reused" {
		t.Fatal(got)
	}
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			responses <- request(handler, http.MethodPatch, path+"/portion", "correct-yogurt", `{"grams":100,"revision":1}`)
		}()
	}
	corrected := decode[nutrition.Meal](t, <-responses, http.StatusOK)
	replayed := decode[nutrition.Meal](t, <-responses, http.StatusOK)
	assertProtein(corrected, 12_000)
	if !reflect.DeepEqual(corrected, replayed) || corrected.ID != created.ID || corrected.Grams != 100 ||
		corrected.Revision != 2 || corrected.Date != created.Date || !corrected.RecordedAt.Equal(created.RecordedAt) {
		t.Fatalf("invalid correction or replay: %+v and %+v", corrected, replayed)
	}
	assertDay(12_000)
	read := decode[nutrition.Meal](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if !reflect.DeepEqual(read, corrected) {
		t.Fatalf("saved correction differs: %+v", read)
	}
	oldCreate := decode[nutrition.Meal](t, request(handler, http.MethodPost, "/v1/meals", "create-yogurt", body), http.StatusCreated)
	if !reflect.DeepEqual(oldCreate, created) {
		t.Fatalf("original response changed on replay: %+v", oldCreate)
	}
	changes := decode[nutrition.SyncPage](t, request(handler, http.MethodGet, changesPath+"?after=0", "", ""), http.StatusOK)
	wantChanges := []nutrition.SyncChange{
		{Cursor: 1, Kind: "upsert", MealID: created.ID, Meal: &created},
		{Cursor: 2, Kind: "upsert", MealID: created.ID, Meal: &corrected},
	}
	if changes.Cursor != 2 || changes.HasMore || !reflect.DeepEqual(changes.Changes, wantChanges) {
		t.Fatalf("sync changes = %+v", changes)
	}
	otherHandler := NewHandler(store, testSessions{account: "other-account"})
	foreign := decode[apiError](t, request(otherHandler, http.MethodPost, "/v1/meals", "foreign", body), http.StatusNotFound)
	missing := decode[apiError](t, request(handler, http.MethodPost, "/v1/meals", "missing",
		strings.Replace(body, strings.ToUpper(version.ID), "9d625080-e84a-4d42-9233-39e75da43b90", 1)), http.StatusNotFound)
	if foreign.Code != "composition_version_not_found" || !reflect.DeepEqual(foreign, missing) {
		t.Fatalf("foreign = %+v, missing = %+v", foreign, missing)
	}
	invalidID := decode[apiError](t, request(handler, http.MethodPost, "/v1/meals", "bad-id",
		strings.Replace(body, strings.ToUpper(version.ID), "not-a-uuid", 1)), http.StatusBadRequest)
	conflict := decode[apiError](t, request(handler, http.MethodPost, "/v1/meals", "two-sources",
		strings.TrimSuffix(body, "}")+`,"protein_mg_per_100g":0}`), http.StatusBadRequest)
	if invalidID.Field != "composition_version_id" || conflict.Field != "protein_mg_per_100g" {
		t.Fatalf("invalid ID = %+v, conflict = %+v", invalidID, conflict)
	}
	assertDay(12_000)
}
