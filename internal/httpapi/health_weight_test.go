package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"lately/internal/accounts"
	"lately/internal/healthweight"
)

const (
	weightSource  = "aaaaaaaa-6a25-4fc6-9130-22ee44fa9911"
	weightOther   = "bbbbbbbb-6a25-4fc6-9130-22ee44fa9911"
	weightEarlier = "cccccccc-6a25-4fc6-9130-22ee44fa9911"
	weightLater   = "dddddddd-6a25-4fc6-9130-22ee44fa9911"
)

func TestWeightSyncFirstPartySessions(t *testing.T) {
	nutritionStore, db := openStore(t, testDatabase(t))
	store := healthweight.NewStore(db)
	if err := store.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	sessions := accounts.NewService(db, testIdentityProvider{}, "")
	mux := http.NewServeMux()
	mux.Handle("/", NewHandler(nutritionStore, sessions))
	weight := NewWeightHandler(store, sessions)
	mux.Handle(WeightPath, weight)
	mux.Handle(WeightSyncPath, weight)
	login := func(subject string) string {
		t.Helper()
		response := exchange(t, mux, subject, challengeForTest(t, mux).Nonce)
		return decode[accounts.IssuedSession](t, response, http.StatusCreated).AccessToken
	}
	read := func(accessToken, path string) healthweight.Snapshot {
		t.Helper()
		response := requestWithToken(mux, accessToken, http.MethodGet, path, "", "")
		snapshot := decode[healthweight.Snapshot](t, response, http.StatusOK)
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("health read is missing Cache-Control: no-store")
		}
		return snapshot
	}
	put := func(accessToken, path, body string) healthweight.SyncState {
		t.Helper()
		response := requestWithToken(mux, accessToken, http.MethodPut, path, "", body)
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("health write is missing Cache-Control: no-store")
		}
		return decode[healthweight.SyncState](t, response, http.StatusOK)
	}
	conflict := func(accessToken, path, body, code string) {
		t.Helper()
		response := requestWithToken(mux, accessToken, http.MethodPut, path, "", body)
		if got := decode[apiError](t, response, http.StatusConflict); got.Code != code {
			t.Fatalf("got conflict %q, want %q", got.Code, code)
		}
	}

	expectUnauthorized(t, requestWithToken(mux, "", http.MethodGet, WeightPath, "", ""))
	expectUnauthorized(t, requestWithToken(mux, "synthetic-mcp-token", http.MethodPut, WeightPath, "", "{}"))

	first := login("weight-owner")
	second := login("weight-owner")
	other := login("weight-other")
	empty := read(first, WeightPath)
	if empty.Sync.Enabled || empty.Sync.SourceID != nil || empty.Sync.LastSyncedAt != nil ||
		empty.Sync.Revision != 0 || empty.Latest != nil || empty.Measurements == nil || len(empty.Measurements) != 0 || empty.HasMore {
		t.Fatalf("unexpected default state: %+v", empty)
	}

	packet := func(revision int64, source string) string {
		return fmt.Sprintf(`{"source_id":%q,"base_revision":%d,"upserts":[{"id":%q,"measured_at":"2025-11-02T06:00:00Z","kilograms":74.25},{"id":%q,"measured_at":"2025-11-04T06:00:00Z","kilograms":74.5}],"deletes":[]}`,
			source, revision, weightEarlier, weightLater)
	}
	conflict(first, WeightPath, packet(0, weightSource), "weight_sync_disabled")
	enable := fmt.Sprintf(`{"enabled":true,"base_revision":0,"source_id":%q}`, weightSource)
	enabled := put(first, WeightSyncPath, enable)
	if !enabled.Enabled || enabled.SourceID == nil || *enabled.SourceID != weightSource || enabled.Revision != 1 || enabled.LastSyncedAt != nil {
		t.Fatalf("unexpected enabled state: %+v", enabled)
	}
	conflict(first, WeightPath, packet(enabled.Revision, weightOther), "weight_source_conflict")
	conflict(other, WeightPath, packet(enabled.Revision, weightSource), "weight_sync_disabled")

	body := packet(enabled.Revision, weightSource)
	saved := put(first, WeightPath, body)
	replay := put(first, WeightPath, body)
	if saved.Revision != enabled.Revision+1 || saved.LastSyncedAt == nil ||
		replay.Revision != saved.Revision || replay.LastSyncedAt == nil ||
		!saved.LastSyncedAt.Equal(*replay.LastSyncedAt) {
		t.Fatalf("replay changed the accepted sync state: saved %+v replay %+v", saved, replay)
	}
	sameVersionDifferentPayload := strings.Replace(body, "74.25", "74.75", 1)
	conflict(first, WeightPath, sameVersionDifferentPayload, "weight_revision_conflict")

	view := read(second, WeightPath)
	if view.Latest == nil || view.Latest.ID != weightLater || view.Latest.Kilograms != 74.5 ||
		len(view.Measurements) != 2 || view.Measurements[0].ID != weightLater ||
		view.Measurements[1].ID != weightEarlier || view.Measurements[1].Kilograms != 74.25 || view.HasMore {
		t.Fatalf("account read did not return both ordered measurements: %+v", view)
	}
	limit := read(second, WeightPath+"?limit=1")
	if !limit.HasMore || len(limit.Measurements) != 1 || limit.Measurements[0].ID != weightLater {
		t.Fatalf("limit has unexpected result: %+v", limit)
	}
	filtered := read(second, WeightPath+"?from=2025-11-02T06%3A00%3A00Z&before=2025-11-04T06%3A00%3A00Z")
	if filtered.Latest == nil || filtered.Latest.ID != weightLater || len(filtered.Measurements) != 1 ||
		filtered.Measurements[0].ID != weightEarlier || filtered.HasMore {
		t.Fatalf("date filter changed the latest measurement or excluded the lower bound: %+v", filtered)
	}
	if otherView := read(other, WeightPath); otherView.Latest != nil || len(otherView.Measurements) != 0 || otherView.Sync.Revision != 0 {
		t.Fatalf("account read exposed another account: %+v", otherView)
	}

	deleteBody := fmt.Sprintf(`{"source_id":%q,"base_revision":%d,"upserts":[],"deletes":[%q]}`, weightSource, saved.Revision, weightLater)
	deleted := put(first, WeightPath, deleteBody)
	conflict(first, WeightPath, body, "weight_revision_conflict")
	conflict(first, WeightPath, packet(deleted.Revision, weightSource), "weight_measurement_deleted")
	disable := fmt.Sprintf(`{"enabled":false,"base_revision":%d}`, deleted.Revision)
	off := put(second, WeightSyncPath, disable)
	if off.Enabled || off.Revision != deleted.Revision+1 {
		t.Fatalf("another session for the owner did not disable sync: %+v", off)
	}
	conflict(first, WeightPath, packet(off.Revision, weightSource), "weight_sync_disabled")
	after := read(first, WeightPath)
	if after.Sync.Enabled || after.Latest == nil || after.Latest.ID != weightEarlier || len(after.Measurements) != 1 {
		t.Fatalf("disabled importer changed or revived history: %+v", after)
	}
}

func TestWeightRequestsRejectAmbiguousInput(t *testing.T) {
	handler := NewWeightHandler(nil, testSessions{account: owner})
	for _, test := range []struct {
		name, method, path, body, field string
	}{
		{"missing consent", http.MethodPut, WeightSyncPath, `{"base_revision":0}`, "enabled"},
		{"null consent", http.MethodPut, WeightSyncPath, `{"enabled":null,"base_revision":0}`, "body"},
		{"duplicate consent", http.MethodPut, WeightSyncPath, `{"enabled":false,"enabled":false,"base_revision":0}`, "body"},
		{"case alias", http.MethodPut, WeightSyncPath, `{"Enabled":false,"base_revision":0}`, "body"},
		{"missing revision", http.MethodPut, WeightSyncPath, `{"enabled":false}`, "base_revision"},
		{"null revision", http.MethodPut, WeightSyncPath, `{"enabled":false,"base_revision":null}`, "body"},
		{"negative revision", http.MethodPut, WeightSyncPath, `{"enabled":false,"base_revision":-1}`, "base_revision"},
		{"missing source", http.MethodPut, WeightSyncPath, `{"enabled":true,"base_revision":0}`, "source_id"},
		{"source on disable", http.MethodPut, WeightSyncPath, `{"enabled":false,"base_revision":0,"source_id":"present"}`, "source_id"},
		{"null source on disable", http.MethodPut, WeightSyncPath, `{"enabled":false,"base_revision":0,"source_id":null}`, "body"},
		{"override account", http.MethodPut, WeightSyncPath, `{"account_id":"other","enabled":false,"base_revision":0}`, "body"},
		{"second JSON object", http.MethodPut, WeightSyncPath, `{"enabled":false,"base_revision":0} {}`, "body"},
		{"query on write", http.MethodPut, WeightSyncPath + "?account=other", `{"enabled":false,"base_revision":0}`, "query"},
		{"missing upserts array", http.MethodPut, WeightPath, `{"source_id":"selected","base_revision":0,"deletes":[]}`, "body"},
		{"null deletes array", http.MethodPut, WeightPath, `{"source_id":"selected","base_revision":0,"upserts":[],"deletes":null}`, "body"},
		{"measurement without timestamp", http.MethodPut, WeightPath, `{"source_id":"selected","base_revision":0,"upserts":[{"id":"sample","kilograms":73}],"deletes":[]}`, "upserts"},
		{"duplicate measurement field", http.MethodPut, WeightPath, `{"source_id":"selected","base_revision":0,"upserts":[{"id":"sample","measured_at":"2025-11-02T06:00:00Z","kilograms":73,"kilograms":74}],"deletes":[]}`, "upserts"},
		{"null measurement", http.MethodPut, WeightPath, `{"source_id":"selected","base_revision":0,"upserts":[null],"deletes":[]}`, "upserts"},
		{"owner from query", http.MethodGet, WeightPath + "?account=other", "", "query"},
		{"duplicate limit", http.MethodGet, WeightPath + "?limit=1&limit=2", "", "limit"},
		{"out of range limit", http.MethodGet, WeightPath + "?limit=101", "", "limit"},
		{"offset missing", http.MethodGet, WeightPath + "?from=2025-11-02T06:00:00", "", "from"},
		{"invalid range", http.MethodGet, WeightPath + "?from=2025-11-04T06:00:00Z&before=2025-11-02T06:00:00Z", "", "before"},
		{"body on read", http.MethodGet, WeightPath, "{}", "body"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := request(handler, test.method, test.path, "", test.body)
			body := decode[apiError](t, response, http.StatusBadRequest)
			if body.Code != "invalid_request" || body.Field != test.field || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected input rejection: %+v %v", body, response.Header())
			}
		})
	}
}
