package fooddatacentral

import (
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"lately/internal/nutrition"
)

const oldSearchRevisionID = testID + 7

func revisionSearchHits() []map[string]any {
	old := testSearchHit(oldSearchRevisionID, testUPC)
	old["publishedDate"] = "2021-05-20"
	current := testSearchHit(testID, testGTIN)
	delete(current, "publishedDate")
	current["publicationDate"] = "2021-10-28"
	oldest := testSearchHit(70000, testGTIN)
	oldest["publishedDate"] = "2021-03-19"
	return []map[string]any{old, current, oldest}
}

func revisionUpdateLog() []map[string]any {
	return []map[string]any{
		{"fdcId": 70000, "publicationDate": "03/19/2021"},
		{"fdcId": testID, "publicationDate": "10/28/2021"},
		{"fdcId": oldSearchRevisionID, "publicationDate": "05/20/2021"},
	}
}

func lookupRevision(t *testing.T, search, detail map[string]any, wantDetails int32) nutrition.ExternalNutrientResult {
	t.Helper()
	var searches, details atomic.Int32
	client := clientForServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fdc/v1/foods/search":
			searches.Add(1)
			writeJSON(t, w, search)
		case "/fdc/v1/food/70001":
			details.Add(1)
			writeJSON(t, w, detail)
		default:
			t.Errorf("unexpected revision request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	result, err := client.Lookup(t.Context(), testIdentity())
	if err != nil || searches.Load() != 1 || details.Load() != wantDetails {
		t.Fatalf("lookup = %+v, %v, %d search and %d detail requests, want 1 and %d",
			result, err, searches.Load(), details.Load(), wantDetails)
	}
	return result
}

func TestLookupSelectsLatestLinkedRevisionFromUnsortedSearch(t *testing.T) {
	for _, market := range []string{"", "United States"} {
		t.Run("market "+market, func(t *testing.T) {
			hits := revisionSearchHits()
			hits[0]["marketCountry"] = market
			// Both date spellings agree, and unrelated results cannot affect the choice.
			hits[1]["publishedDate"] = "10/28/2021"
			unrelated := testSearchHit(79999, testUPC)
			unrelated["dataType"] = "Foundation"
			unrelated["publishedDate"] = "invalid"
			hits = append(hits, unrelated, testSearchHit(79998, "4006381333931"))

			detail, history := testDetail(), revisionUpdateLog()
			detail["marketCountry"] = market
			history[2]["marketCountry"] = market
			history[2]["gtinUpc"] = testGTIN
			history[2]["dataType"] = "Branded"
			detail["foodUpdateLog"] = history

			result := lookupRevision(t, testSearchPage(hits...), detail, 1)
			want := []nutrition.ExternalNutrientCandidate{
				{NutrientCode: "protein", AmountMilli: 14_290, Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
			}
			if result.Status != "found" || result.SourceURL != productOrigin+"70001/nutrients" ||
				!reflect.DeepEqual(result.Nutrients, want) {
				t.Fatalf("latest linked detail = %+v, want %+v", result, want)
			}
		})
	}
}

func TestLookupRejectsUnprovenRevisionSelection(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func([]map[string]any)
	}{
		{"latest date tie", func(hits []map[string]any) { hits[0]["publishedDate"] = "2021-10-28" }},
		{"invalid old date", func(hits []map[string]any) { hits[0]["publishedDate"] = "2021-02-30" }},
		{"missing old date", func(hits []map[string]any) { delete(hits[0], "publishedDate") }},
		{"future date", func(hits []map[string]any) {
			hits[0]["publishedDate"] = time.Now().UTC().AddDate(0, 0, 2).Format(time.DateOnly)
		}},
		{"conflicting date aliases", func(hits []map[string]any) { hits[1]["publishedDate"] = "2021-10-27" }},
		{"duplicate exact ID with contradictory date", func(hits []map[string]any) { hits[0]["fdcId"] = testID }},
		{"same ID assigned another GTIN", func(hits []map[string]any) {
			hits[0]["fdcId"], hits[0]["gtinUpc"] = testID, "4006381333931"
		}},
		{"different search markets", func(hits []map[string]any) {
			hits[0]["marketCountry"], hits[1]["marketCountry"] = "Canada", "United States"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			hits := revisionSearchHits()
			test.edit(hits)
			result := lookupRevision(t, testSearchPage(hits...), nil, 0)
			if result.Status != "identity_mismatch" || len(result.Nutrients) != 0 {
				t.Fatalf("ambiguous search returned %+v", result)
			}
		})
	}
}

func TestLookupRejectsLatestRevisionWithoutSufficientDetailEvidence(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(map[string]any, []map[string]any)
	}{
		{"older ID missing", func(detail map[string]any, history []map[string]any) { detail["foodUpdateLog"] = history[:2] }},
		{"empty history", func(detail map[string]any, _ []map[string]any) { delete(detail, "foodUpdateLog") }},
		{"older date disagrees", func(_ map[string]any, history []map[string]any) { history[2]["publicationDate"] = "05/21/2021" }},
		{"same old ID in log with conflicting dates", func(detail map[string]any, history []map[string]any) {
			detail["foodUpdateLog"] = append(history, map[string]any{"fdcId": oldSearchRevisionID, "publicationDate": "05/21/2021"})
		}},
		{"older GTIN disagrees", func(_ map[string]any, history []map[string]any) { history[2]["gtinUpc"] = "4006381333931" }},
		{"older type disagrees", func(_ map[string]any, history []map[string]any) { history[2]["dataType"] = "Foundation" }},
		{"detail market disagrees", func(detail map[string]any, _ []map[string]any) { detail["marketCountry"] = "Canada" }},
		{"older market disagrees", func(_ map[string]any, history []map[string]any) { history[2]["marketCountry"] = "Canada" }},
		{"current weight disagrees", func(detail map[string]any, _ []map[string]any) { detail["packageWeight"] = "500 g" }},
		{"current date disagrees", func(detail map[string]any, _ []map[string]any) { detail["publicationDate"] = "10/29/2021" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			hits := revisionSearchHits()
			hits[0]["marketCountry"] = "United States"
			detail, history := testDetail(), revisionUpdateLog()
			detail["foodUpdateLog"] = history
			test.edit(detail, history)
			result := lookupRevision(t, testSearchPage(hits...), detail, 1)
			if result.Status != "identity_mismatch" || len(result.Nutrients) != 0 {
				t.Fatalf("unproven latest detail returned %+v", result)
			}
		})
	}
}

func TestLookupSingleHitKeepsPriorHistoryDateValidation(t *testing.T) {
	hit := testSearchHit(testID, testUPC)
	hit["marketCountry"] = "United States"
	detail := testDetail()
	detail["marketCountry"] = "United States"
	detail["foodUpdateLog"] = []map[string]any{
		{"fdcId": testID, "publicationDate": "10/28/2021"},
		{"fdcId": 70000, "publicationDate": "03/19/2021", "marketCountry": "Canada",
			"gtinUpc": "4006381333931", "dataType": "Foundation"},
		{"fdcId": 70000, "publicationDate": "03/20/2021"},
	}
	search := testSearchPage(hit)
	if result := lookupRevision(t, search, detail, 1); result.Status != "found" || len(result.Nutrients) != 1 {
		t.Fatalf("extra metadata in single-hit history changed accepted result: %+v", result)
	}

	detail["marketCountry"] = "Canada"
	if result := lookupRevision(t, search, detail, 1); result.Status != "identity_mismatch" || len(result.Nutrients) != 0 {
		t.Fatalf("single-hit search and detail disagree on market: %+v", result)
	}
}

func TestLookupDoesNotResolveRevisionsFromTruncatedSearch(t *testing.T) {
	search := testSearchPage(revisionSearchHits()...)
	search["totalHits"], search["totalPages"] = searchPageSize+1, 2
	result := lookupRevision(t, search, nil, 0)
	if result.Status != "identity_mismatch" || len(result.Nutrients) != 0 {
		t.Fatalf("truncated group returned %+v", result)
	}
}
