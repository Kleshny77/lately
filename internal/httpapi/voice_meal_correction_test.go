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

func voiceCorrectionBody(t *testing.T, revision int64, grams int, transcript string) string {
	t.Helper()
	body, err := json.Marshal(nutrition.CorrectPortion{Revision: revision, Grams: grams, VoiceTranscript: &transcript})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestConfirmedVoiceCorrection(t *testing.T) {
	config := testDatabase(t)
	store, pool := openStore(t, config)
	handler := NewHandler(store, testSessions{account: owner})
	const creation = "  Две порции йогурта. \n "
	const correction = " \tВчера, на самом деле одну порцию.\r\n Проверь массу. 🫐 "
	const createBody = `{"name":"Йогурт","date":"2026-11-23","grams":250,"protein_mg_per_100g":12000,"voice_transcript":"  Две порции йогурта. \n "}`
	created := decode[nutrition.Meal](t, request(handler, http.MethodPost, mealsPath, "create-before-voice-correction", createBody), http.StatusCreated)
	mealPath := mealsPath + "/" + created.ID
	portionPath := mealPath + "/portion"
	body := voiceCorrectionBody(t, 1, 125, correction)
	edit := func(operation, candidate string) *httptest.ResponseRecorder {
		return request(handler, http.MethodPatch, portionPath, operation, candidate)
	}
	const operation = "correct-voice-meal"
	accepted := edit(operation, body)
	corrected := decode[nutrition.Meal](t, accepted, http.StatusOK)
	if corrected.ID != created.ID || corrected.Name != created.Name || corrected.Date != voiceEventDate ||
		!corrected.RecordedAt.Equal(created.RecordedAt) || corrected.Grams != 125 || corrected.Revision != 2 ||
		corrected.ProteinMg == nil || *corrected.ProteinMg != 15000 {
		t.Fatalf("unexpected corrected portion: %+v", corrected)
	}
	summary := decode[nutrition.Summary](t, request(handler, http.MethodGet, "/v1/nutrition/days/"+voiceEventDate, "", ""), http.StatusOK)
	if summary.MealCount != 1 || summary.KnownProtein == nil || *summary.KnownProtein != 15000 {
		t.Fatalf("unexpected day summary after correction: %+v", summary)
	}

	replayed := edit(operation, body)
	if replayed.Code != http.StatusOK || replayed.Body.String() != accepted.Body.String() {
		t.Fatalf("correction replay changed: %d %s", replayed.Code, replayed.Body)
	}
	conflict := edit("stale-voice-correction", body)
	stale := decode[apiError](t, conflict, http.StatusConflict)
	if stale.Code != "revision_conflict" || !reflect.DeepEqual(stale.Current, &corrected) {
		t.Fatalf("stale version did not return current meal: %+v", stale)
	}
	foreign := NewHandler(store, testSessions{account: "other-account"})
	expectStockError(t, request(foreign, http.MethodPatch, portionPath, "foreign-voice-correction", body),
		http.StatusNotFound, "meal_not_found", "")
	for _, test := range []struct {
		name, text string
	}{
		{"blank", " \t\u00a0 \n"},
		{"nul", "a\x00b"},
		{"too-long", strings.Repeat("🫐", 2001)},
	} {
		expectStockError(t, edit("invalid-text-"+test.name, voiceCorrectionBody(t, 2, 130, test.text)),
			http.StatusBadRequest, "invalid_request", voiceField)
	}

	history := request(handler, http.MethodGet, mealPath+"/revisions", "", "")
	if got := decode[[]nutrition.Meal](t, history, http.StatusOK); !reflect.DeepEqual(got, []nutrition.Meal{created, corrected}) {
		t.Fatalf("retry or rejected command changed history: %+v", got)
	}
	sync := request(handler, http.MethodGet, changesPath+"?after=1", "", "")
	if got := decode[nutrition.SyncPage](t, sync, http.StatusOK); got.Cursor != 2 || !reflect.DeepEqual(got.Changes,
		[]nutrition.SyncChange{{Cursor: 2, Kind: "upsert", MealID: created.ID, Meal: &corrected}}) {
		t.Fatalf("retry or rejected command changed sync: %+v", got)
	}
	assertVoiceTextPrivate(t, accepted, conflict, history, sync)

	later := decode[nutrition.Meal](t, edit("typed-correction", `{"revision":2,"grams":110}`), http.StatusOK)
	if later.Revision != 3 || later.Grams != 110 {
		t.Fatalf("typed correction failed: %+v", later)
	}
	nullReplay := edit("typed-correction", `{"revision":2,"grams":110,"voice_transcript":null}`)
	if got := decode[nutrition.Meal](t, nullReplay, http.StatusOK); !reflect.DeepEqual(got, later) {
		t.Fatalf("explicit null changed the ordinary correction: %+v", got)
	}
	pool.Close()
	store, pool = openStore(t, config)
	handler = NewHandler(store, testSessions{account: owner})
	restarted := edit(operation, body)
	if restarted.Code != http.StatusOK || restarted.Body.String() != accepted.Body.String() {
		t.Fatalf("correction replay changed after reconnect and newer revision: %d %s", restarted.Code, restarted.Body)
	}
	expectStockError(t, edit(operation, voiceCorrectionBody(t, 1, 125, correction+" ")),
		http.StatusConflict, "operation_id_reused", "")
	var original, revisionText string
	var otherRevisionTexts int
	err := pool.QueryRow(t.Context(), `SELECT m.voice_transcript, r.voice_transcript,
		(SELECT count(voice_transcript) FROM meal_revisions WHERE account_id=$1 AND meal_id=$2 AND revision<>2)
		FROM meals m JOIN meal_revisions r ON (r.account_id, r.meal_id)=(m.account_id, m.id)
		WHERE m.account_id=$1 AND m.id=$2 AND r.revision=2`, owner, created.ID).Scan(&original, &revisionText, &otherRevisionTexts)
	if err != nil || original != creation || revisionText != correction || otherRevisionTexts != 0 {
		t.Fatalf("transcript did not stay on its own row: other counted=%d, err=%v", otherRevisionTexts, err)
	}
	read := request(handler, http.MethodGet, mealPath, "", "")
	if got := decode[nutrition.Meal](t, read, http.StatusOK); !reflect.DeepEqual(got, later) {
		t.Fatalf("replaying old correction changed latest meal: %+v", got)
	}
	assertVoiceTextPrivate(t, restarted, read, nullReplay)
}

func TestVoiceCorrectionEscapedUnicodeAndRollback(t *testing.T) {
	store, pool := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	meal := decode[nutrition.Meal](t, request(handler, http.MethodPost, mealsPath, "create-for-retry", create), http.StatusCreated)
	path := mealsPath + "/" + meal.ID + "/portion"
	const operation = "correct-after-rollback"
	body := `{"revision":1,"grams":28,"voice_transcript":"` + strings.Repeat(`\ud83e\uded0`, 2000) + `"}`
	if len(body) <= 4096 || len(body) >= mealBodyLimitBytes {
		t.Fatalf("invalid escaped body size: %d", len(body))
	}
	expectStockError(t, request(handler, http.MethodPatch, path, operation, strings.Repeat(" ", mealBodyLimitBytes)+body),
		http.StatusBadRequest, "invalid_request", "body")
	if _, err := pool.Exec(t.Context(), `ALTER TABLE meal_changes ADD CONSTRAINT reject_correction CHECK (cursor < 2)`); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, request(handler, http.MethodPatch, path, operation, body), http.StatusInternalServerError)
	if loaded, err := store.Meal(t.Context(), owner, meal.ID); err != nil || !reflect.DeepEqual(loaded, meal) {
		t.Fatalf("failed sync did not roll back the meal: %+v, %v", loaded, err)
	}
	if versions, err := store.History(t.Context(), owner, meal.ID); err != nil || !reflect.DeepEqual(versions, []nutrition.Meal{meal}) {
		t.Fatalf("failed sync left a new revision: %+v, %v", versions, err)
	}
	if _, err := pool.Exec(t.Context(), `ALTER TABLE meal_changes DROP CONSTRAINT reject_correction`); err != nil {
		t.Fatal(err)
	}
	accepted := request(handler, http.MethodPatch, path, operation, body)
	expectStatus(t, accepted, http.StatusOK)
	assertVoiceTextPrivate(t, accepted)
	var transcript string
	err := pool.QueryRow(t.Context(), `SELECT voice_transcript FROM meal_revisions
		WHERE account_id=$1 AND meal_id=$2 AND revision=2`, owner, meal.ID).Scan(&transcript)
	if err != nil || transcript != strings.Repeat("🫐", 2000) {
		t.Fatalf("escaped Unicode boundary did not survive retry: %v", err)
	}
}
