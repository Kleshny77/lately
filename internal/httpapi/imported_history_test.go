package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestImportedHistoryRejectsAnonymousAndAccountOverrides(t *testing.T) {
	handler := NewImportedHistoryHandler(nil, testSessions{account: owner})
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodGet, ImportedHistoryPath, "", ""))
	expectUnauthorized(t, requestWithToken(handler, "invalid", http.MethodGet, ImportedHistoryPath, "", ""))
	response := request(handler, http.MethodGet, ImportedHistoryPath+"?account_id=other-account", "", "")
	expectStatus(t, response, http.StatusBadRequest)
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing Cache-Control: no-store")
	}
}

func TestImportedHistoryAccountScopedProjection(t *testing.T) {
	config := testDatabase(t)
	pool, err := pgxpool.NewWithConfig(t.Context(), config.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	table := pgx.Identifier{config.ConnConfig.RuntimeParams["search_path"], "imported_history"}
	read := func(account string) *importedHistoryResponse {
		t.Helper()
		handler := newImportedHistoryHandler(pool, testSessions{account: account}, table)
		response := request(handler, http.MethodGet, ImportedHistoryPath, "", "")
		result := decode[importedHistoryResponse](t, response, http.StatusOK)
		if response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), "private archive note") || result.Meals == nil {
			t.Fatalf("unsafe archive response: %s %v", response.Body, response.Header())
		}
		return &result
	}
	if result := read(owner); len(result.Meals) != 0 {
		t.Fatal("archive missing must return an empty array")
	}
	if _, err := pool.Exec(t.Context(), `CREATE TABLE `+table.Sanitize()+` (
		account_id text NOT NULL, source_table text NOT NULL, source_id text NOT NULL, payload jsonb NOT NULL,
		PRIMARY KEY (account_id, source_table, source_id))`); err != nil {
		t.Fatal(err)
	}
	fixtures := []struct{ account, sourceTable, id, payload string }{
		{owner, "records", "meal-1", `{"id":"meal-1","kind":"meal","active":1,"observed_date":"2026-01-02","raw_json":"private archive note"}`},
		{owner, "meal_records", "meal-1", `{"record_id":"meal-1","food":"Synthetic meal","portion":"100 g","meal_time":"12:30","calories":80.25,"protein_g":0,"fat_g":null,"carbs_g":2.5,"note":"private archive note"}`},
		{"other-account", "records", "meal-1", `{"id":"meal-1","kind":"meal","active":1,"observed_date":"2026-01-03"}`},
		{"other-account", "meal_records", "meal-1", `{"record_id":"meal-1","food":"Foreign meal"}`},
		{owner, "records", "undated", `{"id":"undated","kind":"meal","active":1,"observed_date":null}`},
		{owner, "meal_records", "undated", `{"record_id":"undated","food":"Undated meal"}`},
		{owner, "records", "inactive", `{"id":"inactive","kind":"meal","active":0,"observed_date":"2026-01-03"}`},
		{owner, "meal_records", "inactive", `{"record_id":"inactive","food":"Inactive meal"}`},
		{owner, "records", "not-meal", `{"id":"not-meal","kind":"weight","active":1}`},
		{owner, "meal_records", "not-meal", `{"record_id":"not-meal","food":"Wrong kind"}`},
		{owner, "records", "missing-owner-detail", `{"id":"missing-owner-detail","kind":"meal","active":1}`},
		{"other-account", "meal_records", "missing-owner-detail", `{"record_id":"missing-owner-detail","food":"Foreign orphan"}`},
	}
	for _, fixture := range fixtures {
		if _, err := pool.Exec(t.Context(), `INSERT INTO `+table.Sanitize()+` VALUES($1,$2,$3,$4::jsonb)`, fixture.account, fixture.sourceTable, fixture.id, fixture.payload); err != nil {
			t.Fatal(err)
		}
	}
	result := read(owner)
	if len(result.Meals) != 2 {
		t.Fatalf("expected two active owner meals: %+v", result)
	}
	meal := result.Meals[0]
	if meal.ID != "meal-1" || meal.Date == nil || *meal.Date != "2026-01-02" || meal.Name != "Synthetic meal" ||
		meal.Portion == nil || *meal.Portion != "100 g" || meal.Time == nil || *meal.Time != "12:30" ||
		meal.Calories == nil || *meal.Calories != 80.25 || meal.ProteinG == nil || *meal.ProteinG != 0 ||
		meal.FatG != nil || meal.CarbsG == nil || *meal.CarbsG != 2.5 {
		t.Fatalf("wrong projected values: %+v", meal)
	}
	if undated := result.Meals[1]; undated.ID != "undated" || undated.Date != nil || undated.Name != "Undated meal" {
		t.Fatalf("wrong undated projection: %+v", undated)
	}
	result = read("other-account")
	if len(result.Meals) != 1 || result.Meals[0].Name != "Foreign meal" || result.Meals[0].Date == nil || *result.Meals[0].Date != "2026-01-03" || result.Meals[0].Calories != nil || result.Meals[0].Portion != nil || result.Meals[0].Time != nil {
		t.Fatalf("wrong foreign projection: %+v", result)
	}
	if result := read("third-account"); len(result.Meals) != 0 {
		t.Fatalf("unrelated account received meals: %+v", result)
	}
}
