package nutrition

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"lately/internal/accounts"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const telegramLaunchTestToken = "123456:fixture-launch-consumption-token"

func TestConsumeTelegramLaunchOnlyOnceAcrossEquivalentConcurrentRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool, verifier := openTelegramLaunchTest(t, ctx)
	now := telegramTestDBTime(t, ctx, pool)
	raw, fingerprint := telegramLaunchTestData(now.Unix(), "fixture=1+2")

	parts := strings.Split(raw, "&")
	for i, pair := range parts {
		if hash, ok := strings.CutPrefix(pair, "hash="); ok {
			parts[i] = "hash=" + strings.ToUpper(hash)
		}
	}
	slices.Reverse(parts)
	reencoded := strings.ReplaceAll(strings.Join(parts, "&"), "%2B", "%2b")

	type attempt struct {
		id  int64
		err error
	}
	start := make(chan struct{})
	results := make(chan attempt, 2)
	for _, candidate := range []string{raw, reencoded} {
		go func() {
			<-start
			id, err := consumeTelegramLaunch(ctx, pool, verifier, candidate)
			results <- attempt{id, err}
		}()
	}
	close(start)

	var accepted, rejected int
	for range 2 {
		result := <-results
		switch {
		case result.id == 42 && result.err == nil:
			accepted++
		case result.id == 0 && errors.Is(result.err, accounts.ErrUnauthorized):
			rejected++
		default:
			t.Fatalf("unexpected launch result id=%d error=%v", result.id, result.err)
		}
	}
	if accepted != 1 || rejected != 1 {
		t.Fatalf("got accepted=%d rejected=%d, want one each", accepted, rejected)
	}

	var stored []byte
	var expiresAt time.Time
	err := pool.QueryRow(ctx, "SELECT fingerprint, expires_at FROM telegram_launches").Scan(&stored, &expiresAt)
	if err != nil || !bytes.Equal(stored, fingerprint[:]) || !expiresAt.Equal(time.Unix(now.Unix()+300, 0)) {
		t.Fatalf("unexpected stored launch: expiry=%v err=%v", expiresAt, err)
	}
}

func TestConsumeTelegramLaunchRollsBackAndPrunesExpiredClaims(t *testing.T) {
	ctx := t.Context()
	pool, verifier := openTelegramLaunchTest(t, ctx)
	now := telegramTestDBTime(t, ctx, pool)
	stale, expiredMarker := telegramLaunchTestData(now.Unix()-301, "expired")
	fresh, freshMarker := telegramLaunchTestData(now.Unix(), "fresh")
	distinct, liveMarker := telegramLaunchTestData(now.Unix(), "another-launch")

	if _, err := pool.Exec(ctx, "INSERT INTO telegram_launches VALUES ($1, $2)",
		expiredMarker[:], time.Unix(now.Unix()-1, 0)); err != nil {
		t.Fatal(err)
	}
	if id, err := consumeTelegramLaunch(ctx, pool, verifier, stale); id != 0 || !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("expired launch returned id=%d err=%v", id, err)
	}
	if id, err := consumeTelegramLaunch(ctx, pool, verifier, distinct); id != 42 || err != nil {
		t.Fatalf("distinct launch returned id=%d err=%v", id, err)
	}
	telegramTestMarker(t, ctx, pool, expiredMarker, false)
	telegramTestMarker(t, ctx, pool, liveMarker, true)

	// A claim and its expired-row cleanup both roll back with the caller.
	if _, err := pool.Exec(ctx, "INSERT INTO telegram_launches VALUES ($1, $2)",
		expiredMarker[:], time.Unix(now.Unix()-1, 0)); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if id, err := verifier.Consume(ctx, tx, fresh); id != 42 || err != nil {
		t.Fatalf("initial claim returned id=%d err=%v", id, err)
	}
	telegramTestMarker(t, ctx, tx, expiredMarker, false)
	telegramTestMarker(t, ctx, tx, freshMarker, true)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	telegramTestMarker(t, ctx, pool, expiredMarker, true)
	telegramTestMarker(t, ctx, pool, freshMarker, false)

	if id, err := verifier.Consume(ctx, tx, "invalid"); id != 0 || !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("invalid proof consulted the failed transaction: id=%d err=%v", id, err)
	}
	if id, err := verifier.Consume(ctx, tx, fresh); id != 0 || !errors.Is(err, pgx.ErrTxClosed) {
		t.Fatalf("storage error was hidden: id=%d err=%v", id, err)
	}

	if id, err := consumeTelegramLaunch(ctx, pool, verifier, fresh); id != 42 || err != nil {
		t.Fatalf("fresh launch was not released by rollback: id=%d err=%v", id, err)
	}
	telegramTestMarker(t, ctx, pool, expiredMarker, false)
	telegramTestMarker(t, ctx, pool, freshMarker, true)
	telegramTestMarker(t, ctx, pool, liveMarker, true)
}

func TestConsumeTelegramLaunchRechecksExpiryAfterWaitingForRolledBackClaim(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	pool, verifier := openTelegramLaunchTest(t, ctx)
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(context.Background())
	waiter, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const waiterName = "telegram-launch-expiry-test"
	if _, err := waiter.Exec(ctx, "SELECT set_config('application_name', $1, true)", waiterName); err != nil {
		_ = waiter.Rollback(ctx)
		t.Fatal(err)
	}
	now := telegramTestDBTime(t, ctx, pool)
	expiresAt := time.Unix(now.Unix()+3, 0)
	raw, fingerprint := telegramLaunchTestData(expiresAt.Unix()-300, "waiting-launch")
	if id, err := verifier.Consume(ctx, blocker, raw); id != 42 || err != nil {
		_ = waiter.Rollback(ctx)
		t.Fatalf("blocking claim returned id=%d err=%v", id, err)
	}

	type attempt struct {
		id        int64
		err       error
		commitErr error
	}
	done := make(chan attempt, 1)
	go func() {
		defer waiter.Rollback(context.Background())
		id, err := verifier.Consume(ctx, waiter, raw)
		// Even a caller that commits unrelated work must not persist a stale claim.
		done <- attempt{id, err, waiter.Commit(ctx)}
	}()

	waitForBlockedQuery(t, ctx, pool, waiterName, "INSERT INTO telegram_launches")
	if _, err := pool.Exec(ctx, "SELECT pg_sleep_until($1)", expiresAt.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	result := <-done
	if result.id != 0 || !errors.Is(result.err, accounts.ErrUnauthorized) || result.commitErr != nil {
		t.Fatalf("unexpected claim after waiting: id=%d error=%v commit=%v", result.id, result.err, result.commitErr)
	}
	telegramTestMarker(t, ctx, pool, fingerprint, false)
}

func TestUpgradeTelegramLaunchGuardFromVersionTwentySeven(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 27)
	store := NewStore(pool)
	const account = "existing-telegram-migration-fixture"
	const source = " Пробная запись.\n "
	const correction = " Уточнение.\t "
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	meal, err := store.Create(ctx, account, "create-before-launch-guard", CreateMeal{
		Name: "Test meal", Date: "2026-11-23", Grams: 75, VoiceTranscript: new(source),
	})
	if err != nil {
		t.Fatal(err)
	}
	command := CorrectPortion{Revision: 1, Grams: 50, VoiceTranscript: new(correction)}
	current, err := correctPortionBeforeConsumedAt(ctx, store, account, "correct-before-launch-guard", meal.ID, command)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotMigrationData(t, pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	expectRecoverySnapshot(t, before, snapshotMigrationData(t, pool))
	var version, launches int
	var original, revised string
	err = pool.QueryRow(ctx, `
		SELECT (SELECT max(version) FROM schema_migrations), (SELECT count(*) FROM telegram_launches),
			meals.voice_transcript, meal_revisions.voice_transcript
		FROM meals JOIN meal_revisions
			ON meal_revisions.account_id=meals.account_id AND meal_revisions.meal_id=meals.id
		WHERE meals.account_id=$1 AND meals.id=$2 AND meal_revisions.revision=2`,
		account, meal.ID).Scan(&version, &launches, &original, &revised)
	if err != nil || version != latestNutritionTestSchema || launches != 0 || original != source || revised != correction {
		t.Fatalf("invalid migrated rows: version=%d launches=%d err=%v", version, launches, err)
	}
	oldReplay, err := store.Correct(ctx, account, "correct-before-launch-guard", meal.ID, command)
	if err != nil || !reflect.DeepEqual(current, oldReplay) {
		t.Fatalf("existing correction replay changed: %+v err=%v", oldReplay, err)
	}
	_, err = pool.Exec(ctx, "INSERT INTO telegram_launches VALUES ($1, clock_timestamp())", []byte{1})
	var check *pgconn.PgError
	if !errors.As(err, &check) || check.Code != "23514" {
		t.Fatalf("short fingerprint did not fail the size check: %v", err)
	}
}

func openTelegramLaunchTest(t *testing.T, ctx context.Context) (*pgxpool.Pool, *accounts.TelegramInitDataVerifier) {
	t.Helper()
	pool := openNutritionTestPool(t, ctx)
	if err := NewStore(pool).Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	verifier, err := accounts.NewTelegramInitDataVerifier(telegramLaunchTestToken)
	if err != nil {
		t.Fatal(err)
	}
	return pool, verifier
}

func telegramTestDBTime(t *testing.T, ctx context.Context, pool *pgxpool.Pool) time.Time {
	t.Helper()
	var now time.Time
	if err := pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

func telegramLaunchTestData(authSeconds int64, queryID string) (string, [sha256.Size]byte) {
	date := strconv.FormatInt(authSeconds, 10)
	const user = "{\"id\":42}"
	values := url.Values{"auth_date": {date}, "query_id": {queryID}, "user": {user}}
	key := hmac.New(sha256.New, []byte("WebAppData"))
	key.Write([]byte(telegramLaunchTestToken))
	mac := hmac.New(sha256.New, key.Sum(nil))
	mac.Write([]byte("auth_date=" + date + "\nquery_id=" + queryID + "\nuser=" + user))
	signature := mac.Sum(nil)
	values.Set("hash", hex.EncodeToString(signature))
	return values.Encode(), sha256.Sum256(signature)
}

func consumeTelegramLaunch(ctx context.Context, pool *pgxpool.Pool, verifier *accounts.TelegramInitDataVerifier, raw string) (int64, error) {
	var id int64
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var err error
		id, err = verifier.Consume(ctx, tx, raw)
		return err
	})
	return id, err
}

func telegramTestMarker(
	t *testing.T, ctx context.Context,
	db interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	},
	fingerprint [sha256.Size]byte, exists bool,
) {
	t.Helper()
	var found bool
	err := db.QueryRow(ctx, "SELECT EXISTS(SELECT FROM telegram_launches WHERE fingerprint=$1)", fingerprint[:]).Scan(&found)
	if err != nil || found != exists {
		t.Fatalf("launch marker exists=%t, want %t (error=%v)", found, exists, err)
	}
}
