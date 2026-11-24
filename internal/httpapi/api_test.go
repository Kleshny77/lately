package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"lately/internal/nutrition"
)

const (
	token  = "synthetic-test-token-not-a-secret"
	owner  = "demo-account"
	create = `{"name":"Тестовый попкорн","date":"2026-11-24","grams":56,"protein_mg_per_100g":12500}`
	date   = "/v1/nutrition/days/2026-11-24"
)

func testDatabase(t *testing.T) *pgxpool.Config {
	t.Helper()
	dsn := os.Getenv("DAILY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("DAILY_TEST_DATABASE_URL is required for PostgreSQL integration")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgxpool.NewWithConfig(t.Context(), config.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := "test_" + strings.ToLower(rand.Text())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(t.Context(), "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	config.ConnConfig.RuntimeParams["search_path"] = schema
	return config
}

func openStore(t *testing.T, config *pgxpool.Config) (*nutrition.Store, *pgxpool.Pool) {
	t.Helper()
	db, err := pgxpool.NewWithConfig(t.Context(), config.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	store := nutrition.NewStore(db)
	if err := store.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{owner, "other-account"} {
		if err := store.EnsureAccount(t.Context(), account); err != nil {
			t.Fatal(err)
		}
	}
	return store, db
}

func request(handler http.Handler, method, path, operation, body string) *httptest.ResponseRecorder {
	return requestWithToken(handler, token, method, path, operation, body)
}

func requestWithToken(handler http.Handler, accessToken, method, path, operation, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if accessToken != "" {
		r.Header.Set("Authorization", "Bearer "+accessToken)
	}
	if operation != "" {
		r.Header.Set("Idempotency-Key", operation)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func expectStatus(t *testing.T, response *httptest.ResponseRecorder, status int) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("got %d, want %d: %s", response.Code, status, response.Body)
	}
}

func decode[T any](t *testing.T, response *httptest.ResponseRecorder, status int) T {
	t.Helper()
	expectStatus(t, response, status)
	var value T
	if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestAuthorizationAndValidation(t *testing.T) {
	handler := NewHandler(nil, testSessions{account: owner})
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", date, nil))
	expectStatus(t, w, http.StatusUnauthorized)
	expectStatus(t, request(handler, "POST", "/v1/meals", "", create), http.StatusBadRequest)
	expectStatus(t, request(handler, "POST", "/v1/meals", "missing-fields", `{"grams":56}`), http.StatusBadRequest)
	expectStatus(t, request(handler, "POST", "/v1/meals", "trailing-json", create+` {}`), http.StatusBadRequest)
	expectStatus(t, request(handler, "GET", "/v1/nutrition/days/2026-02-30", "", ""), http.StatusBadRequest)
}

func TestMealLifecycle(t *testing.T) {
	config := testDatabase(t)
	store, pool := openStore(t, config)
	handler := NewHandler(store, testSessions{account: owner})
	created := request(handler, "POST", "/v1/meals", "create-1", create)
	meal := decode[nutrition.Meal](t, created, http.StatusCreated)
	if meal.Revision != 1 || meal.Grams != 56 || meal.ProteinMg == nil || *meal.ProteinMg != 7000 {
		t.Fatalf("creation: %+v", meal)
	}
	path := created.Header().Get("Location")
	if path != "/v1/meals/"+meal.ID {
		t.Fatal(path)
	}
	unknown := decode[nutrition.Meal](t, request(handler, "POST", "/v1/meals", "create-2",
		`{"name":"Тестовый чай","date":"2026-11-24","grams":200}`), http.StatusCreated)
	if unknown.ProteinMg != nil {
		t.Fatal("missing protein was given a value")
	}
	change := `{"grams":28,"revision":1}`
	accepted := request(handler, "PATCH", path+"/portion", "correct-1", change)
	fixed := decode[nutrition.Meal](t, accepted, http.StatusOK)
	if fixed.ID != meal.ID || fixed.Revision != 2 || fixed.Grams != 28 || fixed.ProteinMg == nil || *fixed.ProteinMg != 3500 {
		t.Fatalf("correction: %+v", fixed)
	}

	pool.Close()
	store, _ = openStore(t, config)
	handler = NewHandler(store, testSessions{account: owner})
	for _, check := range []struct {
		request  *httptest.ResponseRecorder
		original *httptest.ResponseRecorder
	}{
		{request(handler, "POST", "/v1/meals", "create-1", create), created},
		{request(handler, "PATCH", path+"/portion", "correct-1", change), accepted},
	} {
		if check.request.Code != check.original.Code || check.request.Body.String() != check.original.Body.String() {
			t.Fatalf("replay after restart: %d %s", check.request.Code, check.request.Body)
		}
	}
	conflict := decode[apiError](t, request(handler, "PATCH", path+"/portion", "correct-2", change), http.StatusConflict)
	if conflict.Code != "revision_conflict" || conflict.Current == nil || conflict.Current.Revision != 2 {
		t.Fatalf("conflict: %+v", conflict)
	}
	reused := decode[apiError](t, request(handler, "PATCH", path+"/portion", "correct-1", `{"grams":20,"revision":2}`), http.StatusConflict)
	if reused.Code != "operation_id_reused" {
		t.Fatal(reused)
	}
	history := decode[[]nutrition.Meal](t, request(handler, "GET", path+"/revisions", "", ""), http.StatusOK)
	if len(history) != 2 || history[0].Grams != 56 || history[1].Grams != 28 {
		t.Fatalf("history: %+v", history)
	}
	summary := decode[nutrition.Summary](t, request(handler, "GET", date, "", ""), http.StatusOK)
	if summary.MealCount != 2 || summary.ProteinCount != 1 || summary.KnownProtein == nil || *summary.KnownProtein != 3500 {
		t.Fatalf("summary: %+v", summary)
	}
	other := NewHandler(store, testSessions{account: "other-account"})
	for _, suffix := range []string{"", "/revisions"} {
		expectStatus(t, request(other, "GET", path+suffix, "", ""), http.StatusNotFound)
	}
	expectStatus(t, request(other, "PATCH", path+"/portion", "other-edit", `{"grams":10,"revision":2}`), http.StatusNotFound)
	empty := decode[nutrition.Summary](t, request(other, "GET", date, "", ""), http.StatusOK)
	if empty.MealCount != 0 || empty.KnownProtein != nil {
		t.Fatalf("other account summary: %+v", empty)
	}
}

func TestConcurrentCommands(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	const attempts = 8
	results := make(chan *httptest.ResponseRecorder, attempts)
	for range attempts {
		go func() { results <- request(handler, "POST", "/v1/meals", "create-concurrent", create) }()
	}
	var id string
	for range attempts {
		meal := decode[nutrition.Meal](t, <-results, http.StatusCreated)
		if id != "" && id != meal.ID {
			t.Fatal("the same operation created two meals")
		}
		id = meal.ID
	}
	path := "/v1/meals/" + id
	for i := range 2 {
		go func() {
			results <- request(handler, "PATCH", path+"/portion", fmt.Sprintf("edit-%d", i),
				fmt.Sprintf(`{"grams":%d,"revision":1}`, 28+i))
		}()
	}
	statuses := make(map[int]int)
	for range 2 {
		statuses[(<-results).Code]++
	}
	if statuses[http.StatusOK] != 1 || statuses[http.StatusConflict] != 1 {
		t.Fatal(statuses)
	}
	meal := decode[nutrition.Meal](t, request(handler, "GET", path, "", ""), http.StatusOK)
	if meal.Revision != 2 {
		t.Fatal(meal.Revision)
	}
	summary := decode[nutrition.Summary](t, request(handler, "GET", date, "", ""), http.StatusOK)
	if summary.MealCount != 1 || summary.KnownProtein == nil || meal.ProteinMg == nil || *summary.KnownProtein != int64(*meal.ProteinMg) {
		t.Fatalf("summary: %+v", summary)
	}
}
