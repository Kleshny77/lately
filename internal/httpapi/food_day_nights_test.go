package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

const foodDayNightTestPath = "/v1/nutrition/food-day-nights/"

func TestFoodDayNightRequiresSession(t *testing.T) {
	handler := NewHandler(nil, testSessions{account: owner})
	path := foodDayNightTestPath + "2026-12-04"
	expectUnauthorized(t, requestWithToken(handler, "", http.MethodGet, path, "", ""))
	expectUnauthorized(t, requestWithToken(handler, "unrecognized-token", http.MethodPut, path, "", `{}`))
}

func TestFoodDayNightConfirmationLifecycle(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	other := NewHandler(store, testSessions{account: "other-account"})
	const foodDate = "2026-12-04"
	const nextDate = "2026-12-05"
	path := foodDayNightTestPath + foodDate
	nextPath := foodDayNightTestPath + nextDate
	previousDayStart := foodDayNightBody(0, "2026-12-03T23:15:00.123456789+03:00", "2026-12-04T07:00:00+03:00", "Europe/Moscow")
	confirmation := func(revision int) string {
		return foodDayNightBody(revision, "2026-12-03T20:15:00.123456999Z", "2026-12-04T04:00:00Z", "Europe/Moscow")
	}
	correction := func(revision int) string {
		return foodDayNightBody(revision, "2026-12-04T02:00:00+03:00", "2026-12-04T08:00:00+03:00", "Europe/Moscow")
	}
	revoke := func(revision int) string {
		return fmt.Sprintf(`{"revision":%d,"starts_at":null,"wakes_at":null,"time_zone":null}`, revision)
	}

	expectFoodDayNight(t, request(handler, http.MethodGet, path, "", ""), foodDate, 0, "", "", "")
	expectFoodDayNight(t, request(handler, http.MethodPut, path, "", previousDayStart), foodDate, 1,
		"2026-12-03T20:15:00.123456Z", "2026-12-04T04:00:00Z", "Europe/Moscow")
	for _, revision := range []int{0, 1} {
		expectFoodDayNight(t, request(handler, http.MethodPut, path, "", confirmation(revision)), foodDate, 1,
			"2026-12-03T20:15:00.123456Z", "2026-12-04T04:00:00Z", "Europe/Moscow")
	}
	expectFoodDayNight(t, request(handler, http.MethodPut, path, "", correction(1)), foodDate, 2,
		"2026-12-03T23:00:00Z", "2026-12-04T05:00:00Z", "Europe/Moscow")
	expectStockError(t, request(handler, http.MethodPut, path, "", confirmation(1)), http.StatusConflict, "revision_conflict", "")
	expectStockError(t, request(handler, http.MethodPut, path, "", correction(0)), http.StatusConflict, "revision_conflict", "")

	expectFoodDayNight(t, request(other, http.MethodGet, path, "", ""), foodDate, 0, "", "", "")
	expectFoodDayNight(t, request(other, http.MethodPut, path, "", confirmation(0)), foodDate, 1,
		"2026-12-03T20:15:00.123456Z", "2026-12-04T04:00:00Z", "Europe/Moscow")
	expectFoodDayNight(t, request(handler, http.MethodGet, path, "", ""), foodDate, 2,
		"2026-12-03T23:00:00Z", "2026-12-04T05:00:00Z", "Europe/Moscow")

	next := foodDayNightBody(0, "2026-12-04T07:30:00+03:00", "2026-12-05T05:00:00+03:00", "Europe/Moscow")
	expectFoodDayNight(t, request(handler, http.MethodPut, nextPath, "", next), nextDate, 1,
		"2026-12-04T04:30:00Z", "2026-12-05T02:00:00Z", "Europe/Moscow")
	for _, revision := range []int{2, 2, 3} {
		expectFoodDayNight(t, request(handler, http.MethodPut, path, "", revoke(revision)), foodDate, 3, "", "", "")
	}
	expectStockError(t, request(handler, http.MethodPut, path, "", correction(2)), http.StatusConflict, "revision_conflict", "")
	expectFoodDayNight(t, request(handler, http.MethodGet, path, "", ""), foodDate, 3, "", "", "")
	expectFoodDayNight(t, request(handler, http.MethodGet, nextPath, "", ""), nextDate, 1,
		"2026-12-04T04:30:00Z", "2026-12-05T02:00:00Z", "Europe/Moscow")
	expectFoodDayNight(t, request(other, http.MethodGet, path, "", ""), foodDate, 1,
		"2026-12-03T20:15:00.123456Z", "2026-12-04T04:00:00Z", "Europe/Moscow")

	clearedBeforeConfirmation := foodDayNightTestPath + "2026-12-06"
	expectFoodDayNight(t, request(handler, http.MethodPut, clearedBeforeConfirmation, "", revoke(0)), "2026-12-06", 1, "", "", "")
	late := foodDayNightBody(0, "2026-12-06T00:00:00Z", "2026-12-06T07:00:00Z", "UTC")
	expectStockError(t, request(handler, http.MethodPut, clearedBeforeConfirmation, "", late), http.StatusConflict, "revision_conflict", "")
}

func TestFoodDayNightRejectsIncompleteOrInvalidConfirmation(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	const foodDate = "2026-12-04"
	path := foodDayNightTestPath + foodDate
	const start = "2026-12-04T02:00:00Z"
	const wake = "2026-12-04T07:00:00Z"
	expectFoodDayNight(t, request(handler, http.MethodPut, path, "", foodDayNightBody(0, start, wake, "UTC")),
		foodDate, 1, start, wake, "UTC")

	for _, test := range []struct {
		name  string
		body  string
		field string
	}{
		{"missing revision", `{"starts_at":null,"wakes_at":null,"time_zone":null}`, "revision"},
		{"null revision", `{"revision":null,"starts_at":null,"wakes_at":null,"time_zone":null}`, "revision"},
		{"negative revision", foodDayNightBody(-1, start, wake, "UTC"), "revision"},
		{"unsafe JSON revision", `{"revision":9007199254740992,"starts_at":null,"wakes_at":null,"time_zone":null}`, "revision"},
		{"missing start", `{"revision":1,"wakes_at":null,"time_zone":null}`, "starts_at"},
		{"missing wake", `{"revision":1,"starts_at":null,"time_zone":null}`, "wakes_at"},
		{"missing zone", `{"revision":1,"starts_at":null,"wakes_at":null}`, "time_zone"},
		{"partial confirmation", `{"revision":1,"starts_at":"2026-12-04T02:00:00Z","wakes_at":null,"time_zone":"UTC"}`, "wakes_at"},
		{"missing offset", foodDayNightBody(1, "2026-12-04T02:00:00", wake, "UTC"), "starts_at"},
		{"invalid offset", foodDayNightBody(1, start, "2026-12-04T07:00:00+00:60", "UTC"), "wakes_at"},
		{"unknown zone", foodDayNightBody(1, start, wake, "Europe/Unreal"), "time_zone"},
		{"host time zone", foodDayNightBody(1, start, wake, "Local"), "time_zone"},
		{"wake date differs in stored zone", foodDayNightBody(1, start, "2026-12-04T23:00:00Z", "Europe/Moscow"), "wakes_at"},
		{"onset precedes prior local date", foodDayNightBody(1, "2026-12-02T23:30:00Z", wake, "UTC"), "starts_at"},
		{"onset equals wake after quantization", foodDayNightBody(1, start, "2026-12-04T02:00:00.000000999Z", "UTC"), "starts_at"},
		{"onset after wake", foodDayNightBody(1, wake, start, "UTC"), "starts_at"},
		{"body tries to override owner", `{"revision":1,"starts_at":null,"wakes_at":null,"time_zone":null,"account_id":"other-account"}`, "body"},
	} {
		t.Run(test.name, func(t *testing.T) {
			expectStockError(t, request(handler, http.MethodPut, path, "", test.body), http.StatusBadRequest, "invalid_request", test.field)
		})
	}
	expectStockError(t, request(handler, http.MethodGet, foodDayNightTestPath+"2026-02-30", "", ""), http.StatusBadRequest, "invalid_request", "date")
	expectFoodDayNight(t, request(handler, http.MethodGet, path, "", ""), foodDate, 1, start, wake, "UTC")
}

func TestFoodDayNightConcurrentConfirmation(t *testing.T) {
	store, _ := openStore(t, testDatabase(t))
	handler := NewHandler(store, testSessions{account: owner})
	const foodDate = "2026-12-04"
	path := foodDayNightTestPath + foodDate
	const start = "2026-12-04T02:00:00Z"
	begin := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, 2)
	for _, wake := range []string{"2026-12-04T07:00:00Z", "2026-12-04T08:00:00Z"} {
		go func() {
			<-begin
			responses <- request(handler, http.MethodPut, path, "", foodDayNightBody(0, start, wake, "UTC"))
		}()
	}
	close(begin)
	first, second := <-responses, <-responses
	if first.Code == http.StatusConflict {
		first, second = second, first
	}
	winner := decode[map[string]any](t, first, http.StatusOK)
	expectStockError(t, second, http.StatusConflict, "revision_conflict", "")
	if winner["revision"] != float64(1) ||
		(winner["wakes_at"] != "2026-12-04T07:00:00Z" && winner["wakes_at"] != "2026-12-04T08:00:00Z") {
		t.Fatalf("unexpected winner: %v", winner)
	}
	stored := decode[map[string]any](t, request(handler, http.MethodGet, path, "", ""), http.StatusOK)
	if !reflect.DeepEqual(stored, winner) {
		t.Fatalf("stored night = %v, want %v", stored, winner)
	}
}

func foodDayNightBody(revision int, start, wake, zone string) string {
	return fmt.Sprintf(`{"revision":%d,"starts_at":%q,"wakes_at":%q,"time_zone":%q}`, revision, start, wake, zone)
}

func expectFoodDayNight(t *testing.T, response *httptest.ResponseRecorder, date string, revision int, start, wake, zone string) {
	t.Helper()
	got := decode[map[string]any](t, response, http.StatusOK)
	want := map[string]any{"date": date, "revision": float64(revision), "starts_at": nil, "wakes_at": nil, "time_zone": nil}
	if start != "" {
		want["starts_at"], want["wakes_at"], want["time_zone"] = start, wake, zone
	}
	if !reflect.DeepEqual(got, want) || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("night = %v, want %v; headers=%v", got, want, response.Header())
	}
}
