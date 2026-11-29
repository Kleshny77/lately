package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"lately/internal/alice"
	"lately/internal/habits"
	"lately/internal/mcpauth"
)

const (
	aliceHabitSubject = "synthetic-alice-owner"
	aliceHabitSkill   = "synthetic-skill"
)

func setupAliceHabit(t *testing.T) (*pgxpool.Pool, *alice.GrantStore, *habits.Store, alice.Binding) {
	t.Helper()
	_, db := openStore(t, testDatabase(t))
	habitStore := habits.NewStore(db)
	grants := alice.NewGrantStore(db)
	if err := habitStore.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := grants.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	binding := alice.Binding{Issuer: "https://auth.example.test", ClientID: "alice-client", Resource: "https://voice.example.test/alice/webhook", SkillID: aliceHabitSkill}
	if _, err := db.Exec(t.Context(), `INSERT INTO account_identities (issuer, subject, account_id)
		VALUES ($1,$2,$3), ($1,'synthetic-alice-peer','other-account')`, binding.Issuer, aliceHabitSubject, owner); err != nil {
		t.Fatal(err)
	}
	if err := grants.SetEnabled(t.Context(), owner, binding, true); err != nil {
		t.Fatal(err)
	}
	return db, grants, habitStore, binding
}

func aliceHabitTestBody(t *testing.T, messageID int, command, zone string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"version": "1.0",
		"meta":    map[string]string{"timezone": zone},
		"request": map[string]string{"type": "SimpleUtterance", "command": command},
		"session": map[string]any{"skill_id": aliceHabitSkill, "session_id": "same-session", "message_id": messageID},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func expectAliceHabitSpeech(t *testing.T, response *httptest.ResponseRecorder, want string) {
	t.Helper()
	reply := decode[aliceWebhookResponse](t, response, http.StatusOK)
	if reply.Version != "1.0" || reply.Response == nil || reply.Response.Text != want ||
		reply.StartAccountLinking != nil || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected Alice response: %s", response.Body)
	}
}

func TestAliceHabitCommand(t *testing.T) {
	db, grants, habitStore, binding := setupAliceHabit(t)
	ctx := t.Context()
	first, err := habitStore.CreateHabit(ctx, owner, "Витамины")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := habitStore.CreateHabit(ctx, "other-account", "Витамины")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := habitStore.CreateCompoundHabit(ctx, owner, "Утро", "2026-11-23", []string{"вода", "зарядка"}); err != nil {
		t.Fatal(err)
	}
	principal := mcpauth.Principal{Issuer: binding.Issuer, ClientID: binding.ClientID, Subject: aliceHabitSubject,
		Scopes: []string{alice.ScopeInvoke, alice.ScopeHabitWrite}}
	readOnly := principal
	readOnly.Scopes = []string{alice.ScopeInvoke}
	verifier := oauthReadTestVerifier{"write": principal, "read-only": readOnly}
	now := time.Date(2026, 11, 23, 21, 5, 0, 0, time.UTC)
	handler := newAliceHandler(nil, verifier, grants, binding, func() time.Time { return now })
	const zone, day, nextDay = "Europe/Moscow", "2026-11-24", "2026-11-25"
	const utterance = "Отметь витамины"
	const success = "Отметила привычку «Витамины» за " + day + "."
	send := func(token, body string) *httptest.ResponseRecorder {
		return requestWithToken(handler, token, http.MethodPost, AliceWebhookPath, "", body)
	}
	checkProgress := func(account, habitID, date string, want int64) {
		t.Helper()
		got, err := habitStore.DailyProgress(ctx, account, habitID, date)
		if err != nil || got.CompletedCount != want {
			t.Fatalf("completed count = %d, want %d, error %v", got.CompletedCount, want, err)
		}
	}
	message := aliceHabitTestBody(t, 1, utterance, zone)
	expectAliceHabitSpeech(t, send("read-only", message), aliceHabitScopeNeeded)
	expectAliceHabitSpeech(t, send("write", `{"account_linking_complete_event":{},`+message[1:]), aliceLinkConfirmed)
	checkProgress(owner, first.ID, day, 0)

	// Concurrent identical messages must share the mark and receipt.
	start := make(chan struct{})
	done := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			<-start
			done <- send("write", message)
		}()
	}
	close(start)
	for range 2 {
		expectAliceHabitSpeech(t, <-done, success)
	}
	checkProgress(owner, first.ID, day, 1)
	checkProgress("other-account", peer.ID, day, 0)

	now = now.Add(24 * time.Hour)
	expectAliceHabitSpeech(t, send("write", aliceHabitTestBody(t, 1, " ОТМЕТЬ  ВИТАМИНЫ ", zone)), success)
	expectAliceHabitSpeech(t, send("write", aliceHabitTestBody(t, 1, utterance, "UTC")), aliceHabitConflict)
	expectAliceHabitSpeech(t, send("write", aliceHabitTestBody(t, 1, "отметь другую", zone)), aliceHabitConflict)
	for _, test := range []struct{ name, zone, want string }{
		{"другую", zone, "Не нашла такую привычку в Lately."},
		{"утро", zone, "Эту привычку нужно отмечать по частям в Lately."},
		{"витамины", "Local", "Не удалось определить дату. Проверьте часовой пояс."},
		{"витамины", "localtime", "Не удалось определить дату. Проверьте часовой пояс."},
		{"витамины", "Not/AZone", "Не удалось определить дату. Проверьте часовой пояс."},
		{"витамины", "", "Не удалось определить дату. Проверьте часовой пояс."},
	} {
		expectAliceHabitSpeech(t, send("write", aliceHabitTestBody(t, 2, "отметь "+test.name, test.zone)), test.want)
	}
	if _, err := habitStore.CreateCompoundHabit(ctx, owner, "ВИТАМИНЫ", "2026-11-23", []string{"первая", "вторая"}); err != nil {
		t.Fatal(err)
	}
	expectAliceHabitSpeech(t, send("write", aliceHabitTestBody(t, 2, utterance, zone)), "Нашла несколько привычек с таким названием.")
	expectAliceHabitSpeech(t, send("write", strings.Replace(message, "SimpleUtterance", "ButtonPressed", 1)), aliceLinkConfirmed)
	checkProgress(owner, first.ID, nextDay, 0)
	if err := grants.SetEnabled(ctx, owner, binding, false); err != nil {
		t.Fatal(err)
	}
	expectAliceHabitSpeech(t, send("write", message), aliceLinkDisabled)
	expectAliceHabitSpeech(t, send("write", aliceHabitTestBody(t, 2, utterance, zone)), aliceLinkDisabled)
	var receipts int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM alice_habit_receipts`).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("expected one applied request, got %d: %v", receipts, err)
	}
}

func TestAliceHabitCommandRevocationOrder(t *testing.T) {
	db, grants, habitStore, binding := setupAliceHabit(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const day = "2026-11-24"
	habit, err := habitStore.CreateHabit(ctx, owner, "Витамины")
	if err != nil {
		t.Fatal(err)
	}
	command := alice.HabitCommand{SessionID: "race-session", HabitName: "витамины", Timezone: "UTC",
		ReceivedAt: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)}
	type outcome struct {
		receipt alice.HabitReceipt
		err     error
	}
	startCommand := func(command alice.HabitCommand) <-chan outcome {
		done := make(chan outcome, 1)
		go func() {
			receipt, err := grants.RecordHabit(ctx, binding, aliceHabitSubject, command)
			done <- outcome{receipt, err}
		}()
		return done
	}

	revoking, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer revoking.Rollback(ctx)
	if _, err := revoking.Exec(ctx, `UPDATE alice_grants SET enabled=false WHERE account_id=$1`, owner); err != nil {
		t.Fatal(err)
	}
	queued := startCommand(command)
	waitForAliceBlock(t, ctx, db, int32(revoking.Conn().PgConn().PID()))
	if err := revoking.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if result := <-queued; !errors.Is(result.err, alice.ErrGrantDenied) || result.receipt != (alice.HabitReceipt{}) {
		t.Fatalf("waiting command did not observe revocation: %+v", result)
	}
	if err := grants.SetEnabled(ctx, owner, binding, true); err != nil {
		t.Fatal(err)
	}

	// Pause the command after it holds the grant and before the receipt can commit.
	blocking, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocking.Rollback(ctx)
	if _, err := blocking.Exec(ctx, `LOCK TABLE alice_habit_receipts IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	command.MessageID++
	running := startCommand(command)
	commandPID := waitForAliceBlock(t, ctx, db, int32(blocking.Conn().PgConn().PID()))
	revoked := make(chan error, 1)
	go func() { revoked <- grants.SetEnabled(ctx, owner, binding, false) }()
	waitForAliceBlock(t, ctx, db, commandPID)
	if err := blocking.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if result := <-running; result.err != nil || result.receipt.Date != day || result.receipt.HabitName != habit.Name {
		t.Fatalf("command holding the grant failed: %+v", result)
	}
	if err := <-revoked; err != nil {
		t.Fatal(err)
	}
	if _, err := grants.RecordHabit(ctx, binding, aliceHabitSubject, command); !errors.Is(err, alice.ErrGrantDenied) {
		t.Fatalf("revoked command could replay: %v", err)
	}
	if progress, err := habitStore.DailyProgress(ctx, owner, habit.ID, day); err != nil || progress.CompletedCount != 1 {
		t.Fatalf("grant race created unexpected progress: %+v (%v)", progress, err)
	}
}

func waitForAliceBlock(t *testing.T, ctx context.Context, db *pgxpool.Pool, blocker int32) int32 {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var pid int32
		err := db.QueryRow(wait, `SELECT pid FROM pg_stat_activity
			WHERE wait_event_type='Lock' AND $1 = ANY(pg_blocking_pids(pid)) LIMIT 1`, blocker).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		select {
		case <-wait.Done():
			t.Fatal("expected SQL statement did not wait for the lock")
		case <-ticker.C:
		}
	}
}
