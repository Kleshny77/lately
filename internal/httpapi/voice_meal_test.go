package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"lately/internal/nutrition"
)

const (
	mealsPath      = "/v1/meals"
	voiceField     = "voice_transcript"
	voiceOperation = "confirmed-voice-meal"
	voiceEventDate = "2026-11-23"
)

func voiceMealBody(t *testing.T, transcript string, productID *string) string {
	t.Helper()
	body, err := json.Marshal(nutrition.CreateMeal{
		Name: "Йогурт", Date: voiceEventDate, Grams: 125, VoiceTranscript: &transcript, ProductID: productID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func assertVoiceTextPrivate(t *testing.T, responses ...*httptest.ResponseRecorder) {
	t.Helper()
	for _, response := range responses {
		if strings.Contains(response.Body.String(), `"voice_transcript"`) {
			t.Fatalf("meal response contains private transcript: %s", response.Body)
		}
	}
}

func TestConfirmedVoiceMeal(t *testing.T) {
	config := testDatabase(t)
	store, pool := openStore(t, config)
	handler := NewHandler(store, testSessions{account: owner})
	const transcript = " \tСегодня записал творог, 300 граммов.\r\n Исправлю после взвешивания. 🫐  "
	body := voiceMealBody(t, transcript, nil)
	post := func(candidate string) *httptest.ResponseRecorder {
		return request(handler, http.MethodPost, mealsPath, voiceOperation, candidate)
	}
	created := post(body)
	meal := decode[nutrition.Meal](t, created, http.StatusCreated)
	path := mealsPath + "/" + meal.ID
	if meal.ID == "" || meal.Revision != 1 || meal.Name != "Йогурт" || meal.Date != voiceEventDate ||
		meal.Grams != 125 || created.Header().Get("Location") != path {
		t.Fatalf("confirmed date, name, or weight changed: %+v", meal)
	}
	checkReplay := func() {
		t.Helper()
		replayed := post(body)
		if replayed.Code != http.StatusCreated || replayed.Body.String() != created.Body.String() ||
			replayed.Header().Get("Location") != path {
			t.Fatalf("a retry returned %d %s", replayed.Code, replayed.Body)
		}
	}
	checkReplay()
	pool.Close()
	store, pool = openStore(t, config)
	handler = NewHandler(store, testSessions{account: owner})
	checkReplay()

	checkStored := func(expected *string, deleted bool, id string) {
		t.Helper()
		var raw *string
		var softDeleted bool
		err := pool.QueryRow(t.Context(), `SELECT voice_transcript, deleted_at IS NOT NULL
			FROM meals WHERE account_id=$1 AND id=$2`, owner, id).Scan(&raw, &softDeleted)
		if err != nil || !reflect.DeepEqual(raw, expected) || softDeleted != deleted {
			t.Fatalf("unexpected transcript or lifecycle for %s: deleted=%t, err=%v", id, softDeleted, err)
		}
	}
	checkStored(new(transcript), false, meal.ID)
	expectStockError(t, post(voiceMealBody(t, transcript+" ", nil)), http.StatusConflict, "operation_id_reused", "")
	for _, test := range []struct {
		name, transcript string
	}{
		{"empty", ""},
		{"whitespace", " \n\t\u00a0 "},
		{"too-long", strings.Repeat("🫐", 2001)},
		{"nul", "до\x00после"},
	} {
		response := request(handler, http.MethodPost, mealsPath, "invalid-voice-"+test.name, voiceMealBody(t, test.transcript, nil))
		expectStockError(t, response, http.StatusBadRequest, "invalid_request", voiceField)
	}
	read := request(handler, http.MethodGet, path, "", "")
	if loaded := decode[nutrition.Meal](t, read, http.StatusOK); !reflect.DeepEqual(loaded, meal) {
		t.Fatalf("GET changed the meal: %+v", loaded)
	}
	expectStatus(t, request(NewHandler(store, testSessions{account: "other-account"}), http.MethodGet, path, "", ""), http.StatusNotFound)
	history := request(handler, http.MethodGet, path+"/revisions", "", "")
	if versions := decode[[]nutrition.Meal](t, history, http.StatusOK); !reflect.DeepEqual(versions, []nutrition.Meal{meal}) {
		t.Fatalf("retry changed history: %+v", versions)
	}
	snapshot := request(handler, http.MethodGet, snapshotPath, "", "")
	if full := decode[nutrition.SyncSnapshot](t, snapshot, http.StatusOK); full.Cursor != 1 || !reflect.DeepEqual(full.Meals, []nutrition.Meal{meal}) {
		t.Fatalf("retry or invalid command changed snapshot: %+v", full)
	}
	sync := request(handler, http.MethodGet, changesPath+"?after=0", "", "")
	changes := decode[nutrition.SyncPage](t, sync, http.StatusOK)
	if changes.Cursor != 1 || !reflect.DeepEqual(changes.Changes,
		[]nutrition.SyncChange{{Cursor: 1, Kind: "upsert", MealID: meal.ID, Meal: &meal}}) {
		t.Fatalf("retry or invalid command added sync changes: %+v", changes)
	}
	summary := decode[nutrition.Summary](t, request(handler, http.MethodGet, "/v1/nutrition/days/"+voiceEventDate, "", ""), http.StatusOK)
	if summary.MealCount != 1 || summary.Date != voiceEventDate {
		t.Fatalf("wrong day summary: %+v", summary)
	}
	assertVoiceTextPrivate(t, created, read, history, snapshot, sync)

	corrected := request(handler, http.MethodPatch, path+"/portion", "correct-voice", `{"revision":1,"grams":120}`)
	if after := decode[nutrition.Meal](t, corrected, http.StatusOK); after.ID != meal.ID || after.Revision != 2 || after.Grams != 120 {
		t.Fatalf("ordinary correction changed contract: %+v", after)
	}
	assertVoiceTextPrivate(t, corrected)
	checkStored(new(transcript), false, meal.ID)
	expectStatus(t, request(handler, http.MethodDelete, path+"?revision=2", "delete-voice", ""), http.StatusNoContent)
	expectStatus(t, request(handler, http.MethodGet, path, "", ""), http.StatusNotFound)
	checkStored(new(transcript), true, meal.ID)

	ordinary := request(handler, http.MethodPost, mealsPath, "ordinary-meal-after-voice", create)
	regular := decode[nutrition.Meal](t, ordinary, http.StatusCreated)
	explicitNull := request(handler, http.MethodPost, mealsPath, "ordinary-meal-after-voice",
		strings.TrimSuffix(create, "}")+`,"voice_transcript":null}`)
	if explicitNull.Code != ordinary.Code || explicitNull.Body.String() != ordinary.Body.String() {
		t.Fatal("absent and null transcript differ for an ordinary meal")
	}
	checkStored(nil, false, regular.ID)

	product := decode[nutrition.Product](t, request(handler, http.MethodPost, "/v1/products", "", `{"name":"Тестовый йогурт"}`),
		http.StatusCreated)
	boundary := strings.Repeat("🫐", 2000)
	productMeal := request(handler, http.MethodPost, mealsPath, "voice-linked-to-product", voiceMealBody(t, boundary, &product.ID))
	linked := decode[nutrition.Meal](t, productMeal, http.StatusCreated)
	if linked.ProductID == nil || *linked.ProductID != product.ID {
		t.Fatalf("product association changed: %+v", linked)
	}
	assertVoiceTextPrivate(t, ordinary, explicitNull, productMeal)
	checkStored(&boundary, false, linked.ID)
}

func TestConfirmedVoiceMealRollback(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	const operation = "voice-after-rollback"
	body := voiceMealBody(t, "Тестовая строка", nil)
	if _, err := pool.Exec(t.Context(), `ALTER TABLE meal_changes ADD CONSTRAINT reject_create CHECK (kind <> 'upsert')`); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, request(handler, http.MethodPost, mealsPath, operation, body), http.StatusInternalServerError)
	var meals, revisions, operations, changes int
	if err := pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM meals), (SELECT count(*) FROM meal_revisions),
		(SELECT count(*) FROM meal_operations), (SELECT count(*) FROM meal_changes)`).Scan(&meals, &revisions, &operations, &changes); err != nil {
		t.Fatal(err)
	}
	if meals != 0 || revisions != 0 || operations != 0 || changes != 0 {
		t.Fatalf("write escaped rollback: meals=%d revisions=%d operations=%d changes=%d", meals, revisions, operations, changes)
	}
	if _, err := pool.Exec(t.Context(), `ALTER TABLE meal_changes DROP CONSTRAINT reject_create`); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, request(handler, http.MethodPost, mealsPath, operation, body), http.StatusCreated)
}
