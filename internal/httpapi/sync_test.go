package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"lately/internal/accounts"
	"lately/internal/nutrition"
)

const (
	snapshotPath = "/v1/sync/snapshot"
	changesPath  = "/v1/sync/changes"
)

func TestSyncAuthorizationAndQueryValidation(t *testing.T) {
	handler := NewHandler(nil, testSessions{account: owner})
	const mealPath = "/v1/meals/9d625080-e84a-4d42-9233-39e75da43b90"
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodGet, snapshotPath, "", ""))
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodGet, changesPath+"?after=0", "", ""))
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodDelete, mealPath+"?revision=1", "delete", ""))

	for _, input := range []struct {
		method    string
		path      string
		operation string
		field     string
	}{
		{http.MethodGet, changesPath, "", "after"},
		{http.MethodGet, changesPath + "?after=-1", "", "after"},
		{http.MethodGet, changesPath + "?after=%2B1", "", "after"},
		{http.MethodGet, changesPath + "?after=01", "", "after"},
		{http.MethodGet, changesPath + "?after=9223372036854775808", "", "after"},
		{http.MethodGet, changesPath + "?after=1&after=2", "", "after"},
		{http.MethodGet, changesPath + "?after=0&limit=", "", "limit"},
		{http.MethodGet, changesPath + "?after=0&limit=0", "", "limit"},
		{http.MethodGet, changesPath + "?after=0&limit=201", "", "limit"},
		{http.MethodGet, changesPath + "?after=0&limit=1&limit=2", "", "limit"},
		{http.MethodGet, changesPath + "?after=%ZZ", "", "query"},
		{http.MethodDelete, mealPath, "delete", "revision"},
		{http.MethodDelete, mealPath + "?revision=0", "delete", "revision"},
		{http.MethodDelete, mealPath + "?revision=01", "delete", "revision"},
		{http.MethodDelete, mealPath + "?revision=1&revision=2", "delete", "revision"},
		{http.MethodDelete, mealPath + "?revision=1", "", "Idempotency-Key"},
	} {
		t.Run(input.method+" "+input.path, func(t *testing.T) {
			response := request(handler, input.method, input.path, input.operation, "")
			got := decode[apiError](t, response, http.StatusBadRequest)
			if got.Code != "invalid_request" || got.Field != input.field {
				t.Fatalf("got %+v, want invalid_request on %s", got, input.field)
			}
		})
	}
}

func TestSyncSnapshotAndPagedReplay(t *testing.T) {
	store, db := openStore(t, testDatabase(t))
	handler := NewHandler(store, accounts.NewService(db, testIdentityProvider{}, ""))
	login := func(subject string) string {
		nonce := challengeForTest(t, handler).Nonce
		return decode[accounts.IssuedSession](t, exchange(t, handler, subject, nonce), http.StatusCreated).AccessToken
	}
	ownerToken, otherToken := login("sync-owner"), login("sync-other")
	send := func(method, path, operation, body string) *httptest.ResponseRecorder {
		return requestWithToken(handler, ownerToken, method, path, operation, body)
	}

	original := decode[nutrition.Meal](t, send(http.MethodPost, "/v1/meals", "create-first", create), http.StatusCreated)
	other := decode[nutrition.Meal](t,
		requestWithToken(handler, otherToken, http.MethodPost, "/v1/meals", "create-first", create), http.StatusCreated)
	initial := decode[nutrition.SyncSnapshot](t, send(http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if initial.Cursor != 1 || !reflect.DeepEqual(initial.Meals, []nutrition.Meal{original}) {
		t.Fatal(initial)
	}
	mealPath := "/v1/meals/" + original.ID
	const correction = `{"grams":28,"revision":1}`
	corrected := decode[nutrition.Meal](t, send(http.MethodPatch, mealPath+"/portion", "correct-first", correction), http.StatusOK)
	added := decode[nutrition.Meal](t, send(http.MethodPost, "/v1/meals", "create-second",
		`{"name":"Тестовый чай","date":"2026-11-24","grams":150}`), http.StatusCreated)
	expectStatus(t,
		requestWithToken(handler, otherToken, http.MethodDelete, mealPath+"?revision=2", "delete-other", ""), http.StatusNotFound)
	conflict := decode[apiError](t, send(http.MethodDelete, mealPath+"?revision=1", "delete-first", ""), http.StatusConflict)
	if conflict.Code != "revision_conflict" || conflict.Current == nil || conflict.Current.Revision != 2 {
		t.Fatalf("wrong conflict: %+v", conflict)
	}
	for range 2 {
		response := send(http.MethodDelete, mealPath+"?revision=2", "delete-first", "")
		expectStatus(t, response, http.StatusNoContent)
		if response.Body.Len() != 0 {
			t.Fatalf("unexpected delete body: %s", response.Body)
		}
	}
	reused := decode[apiError](t, send(http.MethodDelete, mealPath+"?revision=1", "delete-first", ""), http.StatusConflict)
	if reused.Code != "operation_id_reused" {
		t.Fatal(reused)
	}
	expectStatus(t, send(http.MethodDelete, mealPath+"?revision=2", "new-delete", ""), http.StatusNotFound)
	expectStatus(t, send(http.MethodPost, "/v1/meals", "create-first", create), http.StatusCreated)
	expectStatus(t, send(http.MethodPatch, mealPath+"/portion", "correct-first", correction), http.StatusOK)
	expectStatus(t, send(http.MethodGet, mealPath, "", ""), http.StatusNotFound)
	expectStatus(t, send(http.MethodGet, mealPath+"/revisions", "", ""), http.StatusNotFound)
	expectStatus(t, send(http.MethodPatch, mealPath+"/portion", "new-edit", `{"grams":28,"revision":2}`), http.StatusNotFound)
	summary := decode[nutrition.Summary](t, send(http.MethodGet, date, "", ""), http.StatusOK)
	if summary.MealCount != 1 || summary.ProteinCount != 0 || summary.KnownProtein != nil {
		t.Fatalf("deleted meal still counted: %+v", summary)
	}

	client := map[string]nutrition.Meal{original.ID: original}
	cursor := initial.Cursor
	firstPageURL := fmt.Sprintf("%s?after=%d&limit=2", changesPath, cursor)
	firstPage := decode[nutrition.SyncPage](t, send(http.MethodGet, firstPageURL, "", ""), http.StatusOK)
	if firstPage.Cursor != 3 || !firstPage.HasMore || !reflect.DeepEqual(firstPage.Changes, []nutrition.SyncChange{
		{Cursor: 2, Kind: "upsert", MealID: original.ID, Meal: &corrected},
		{Cursor: 3, Kind: "upsert", MealID: added.ID, Meal: &added},
	}) {
		t.Fatal(firstPage)
	}
	// A client loses the connection after applying the first item and retries the saved cursor.
	client[original.ID] = *firstPage.Changes[0].Meal
	retried := decode[nutrition.SyncPage](t, send(http.MethodGet, firstPageURL, "", ""), http.StatusOK)
	if !reflect.DeepEqual(firstPage, retried) {
		t.Fatalf("retry changed the page: %+v", retried)
	}
	for _, change := range retried.Changes {
		client[change.MealID] = *change.Meal
	}
	cursor = retried.Cursor
	last := decode[nutrition.SyncPage](t,
		send(http.MethodGet, fmt.Sprintf("%s?after=%d", changesPath, cursor), "", ""), http.StatusOK)
	if last.Cursor != 4 || last.HasMore || !reflect.DeepEqual(last.Changes,
		[]nutrition.SyncChange{{Cursor: 4, Kind: "delete", MealID: original.ID}}) {
		t.Fatal(last)
	}
	delete(client, last.Changes[0].MealID)
	latest := decode[nutrition.SyncSnapshot](t, send(http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if len(client) != 1 || !reflect.DeepEqual(client[added.ID], added) ||
		latest.Cursor != last.Cursor || !reflect.DeepEqual(latest.Meals, []nutrition.Meal{client[added.ID]}) {
		t.Fatalf("client and snapshot differ: %+v vs %+v", client, latest)
	}
	empty := decode[nutrition.SyncPage](t,
		send(http.MethodGet, fmt.Sprintf("%s?after=%d", changesPath, last.Cursor), "", ""), http.StatusOK)
	if empty.Cursor != last.Cursor || empty.HasMore || empty.Changes == nil || len(empty.Changes) != 0 {
		t.Fatal(empty)
	}
	otherPage := decode[nutrition.SyncPage](t,
		requestWithToken(handler, otherToken, http.MethodGet, changesPath+"?after=0", "", ""), http.StatusOK)
	if otherPage.Cursor != 1 || otherPage.HasMore || !reflect.DeepEqual(otherPage.Changes,
		[]nutrition.SyncChange{{Cursor: 1, Kind: "upsert", MealID: other.ID, Meal: &other}}) {
		t.Fatal(otherPage)
	}
}

func TestSyncCursorRequiresFreshSnapshot(t *testing.T) {
	store, db := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	check := func(query string) {
		t.Helper()
		err := decode[apiError](t, request(handler, http.MethodGet, changesPath+query, "", ""), http.StatusGone)
		if err.Code != "snapshot_required" {
			t.Fatal(err)
		}
	}
	check("?after=9223372036854775807")
	if _, err := db.Exec(t.Context(), "UPDATE accounts SET sync_cursor=10001 WHERE id=$1", owner); err != nil {
		t.Fatal(err)
	}
	check("?after=0")
	snapshot := decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if snapshot.Cursor != 10001 || snapshot.Meals == nil || len(snapshot.Meals) != 0 {
		t.Fatal(snapshot)
	}
	page := decode[nutrition.SyncPage](t,
		request(handler, http.MethodGet, changesPath+"?after=10001&limit=200", "", ""), http.StatusOK)
	if page.Cursor != snapshot.Cursor || page.HasMore || page.Changes == nil || len(page.Changes) != 0 {
		t.Fatal(page)
	}
}

func TestSyncRequireSnapshotRequestValidation(t *testing.T) {
	// Use a nil store to prove the guard runs after authorization and validation,
	// without reading the change journal.
	handler := NewHandlerWithOptions(nil, testSessions{account: owner}, nil, nil, nil, HandlerOptions{SyncRequireSnapshot: true})
	for _, query := range []string{"?after=0", "?after=3", "?after=9223372036854775807", "?after=%ZZ"} {
		expectUnauthorized(t, requestWithToken(handler, "", http.MethodGet, changesPath+query, "", ""))
	}
	for _, input := range []struct{ query, field string }{
		{"?after=%ZZ", "query"},
		{"", "after"},
		{"?after=-1", "after"},
		{"?after=0&after=3", "after"},
		{"?after=3&limit=0", "limit"},
		{"?after=3&limit=201", "limit"},
		{"?after=3&limit=1&limit=2", "limit"},
	} {
		got := decode[apiError](t, request(handler, http.MethodGet, changesPath+input.query, "", ""), http.StatusBadRequest)
		if got.Code != "invalid_request" || got.Field != input.field {
			t.Errorf("%q: got %+v, want invalid_request on %s", input.query, got, input.field)
		}
	}
	for _, query := range []string{"?after=0", "?after=3&limit=1", "?after=9223372036854775807"} {
		response := request(handler, http.MethodGet, changesPath+query, "", "")
		got := decode[apiError](t, response, http.StatusGone)
		if got.Code != "snapshot_required" || response.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%q: got %+v, headers %v", query, got, response.Header())
		}
	}
	expectStatus(t, request(handler, http.MethodPost, changesPath+"?after=3", "", ""), http.StatusMethodNotAllowed)
}

func TestSyncRequireSnapshotAfterRestore(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	sessions := testSessions{account: owner}
	normal := NewHandler(store, sessions)
	for i := 1; i <= 3; i++ {
		decode[nutrition.Meal](t, request(normal, http.MethodPost, "/v1/meals", fmt.Sprintf("restored-%d", i), create), http.StatusCreated)
	}
	before := decode[nutrition.SyncSnapshot](t, request(normal, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if before.Cursor != 3 || len(before.Meals) != 3 {
		t.Fatal(before)
	}
	checkSnapshot := func(handler http.Handler, want nutrition.SyncSnapshot) {
		t.Helper()
		got := decode[nutrition.SyncSnapshot](t, request(handler, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("snapshot = %+v, want %+v", got, want)
		}
		for range 2 {
			err := decode[apiError](t, request(handler, http.MethodGet, fmt.Sprintf("%s?after=%d", changesPath, want.Cursor), "", ""), http.StatusGone)
			if err.Code != "snapshot_required" {
				t.Fatal(err)
			}
		}
	}
	newProtectedHandler := func() http.Handler {
		return NewHandlerWithOptions(store, sessions, nil, nil, nil, HandlerOptions{SyncRequireSnapshot: true})
	}
	protected := newProtectedHandler()
	checkSnapshot(protected, before)
	added := decode[nutrition.Meal](t, request(protected, http.MethodPost, "/v1/meals", "after-restore", create), http.StatusCreated)
	after := decode[nutrition.SyncSnapshot](t, request(normal, http.MethodGet, snapshotPath, "", ""), http.StatusOK)
	if after.Cursor != 4 || len(after.Meals) != 4 {
		t.Fatal(after)
	}
	checkSnapshot(protected, after)
	checkSnapshot(newProtectedHandler(), after)
	page := decode[nutrition.SyncPage](t, request(normal, http.MethodGet, changesPath+"?after=3", "", ""), http.StatusOK)
	if page.Cursor != 4 || page.HasMore || !reflect.DeepEqual(page.Changes, []nutrition.SyncChange{{Cursor: 4, Kind: "upsert", MealID: added.ID, Meal: &added}}) {
		t.Fatal(page)
	}
	empty := decode[nutrition.SyncPage](t, request(normal, http.MethodGet, changesPath+"?after=4", "", ""), http.StatusOK)
	if empty.Cursor != 4 || empty.HasMore || len(empty.Changes) != 0 {
		t.Fatal(empty)
	}
}
