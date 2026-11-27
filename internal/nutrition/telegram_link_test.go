package nutrition

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"lately/internal/accounts"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestLinkTelegramRequiresActiveNonDevelopmentSession(t *testing.T) {
	ctx := t.Context()
	pool, verifier := openTelegramLaunchTest(t, ctx)
	service := accounts.NewService(pool, nil, "")
	const owner = "active-telegram-owner"
	const other = "other-oidc-owner"
	now := telegramTestDBTime(t, ctx, pool)
	active := saveTelegramLinkSession(t, ctx, pool, owner, 1, now, now.Add(time.Hour), false, nil)
	development := saveTelegramLinkSession(t, ctx, pool, owner, 2, now, now.Add(time.Hour), true, nil)
	expired := saveTelegramLinkSession(t, ctx, pool, owner, 3, now, now.Add(-time.Minute), false, nil)
	revoked := saveTelegramLinkSession(t, ctx, pool, owner, 4, now, now.Add(time.Hour), false, &now)
	if err := NewStore(pool).EnsureAccount(ctx, other); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1, '42', $2)",
		"https://identity.example.test", other); err != nil {
		t.Fatal(err)
	}

	raw, marker := telegramLaunchTestData(now.Unix(), "first-link")
	for _, token := range []string{"", "malformed-token", telegramLinkToken(5), development, expired, revoked} {
		expectTelegramLinkDenied(t, service.LinkTelegram(ctx, token, raw, verifier))
	}
	developmentService := accounts.NewService(pool, nil, owner)
	expectTelegramLinkDenied(t, developmentService.LinkTelegram(ctx, active, raw, verifier))
	expectTelegramLinkDenied(t, service.LinkTelegram(ctx, active, "invalid-launch", verifier))
	telegramTestMarker(t, ctx, pool, marker, false)
	expectTelegramLinkCounts(t, pool, 2, 4, 0, 0)

	if err := service.LinkTelegram(ctx, active, raw, verifier); err != nil {
		t.Fatal(err)
	}
	expectTelegramLinkDenied(t, service.LinkTelegram(ctx, active, raw, verifier))
	telegramTestMarker(t, ctx, pool, marker, true)

	fresh, freshMarker := telegramLaunchTestData(now.Unix(), "fresh-proof-same-owner")
	if err := service.LinkTelegram(ctx, active, fresh, verifier); err != nil {
		t.Fatal(err)
	}
	telegramTestMarker(t, ctx, pool, freshMarker, true)
	expectTelegramLinkOwner(t, pool, owner)
	expectTelegramLinkCounts(t, pool, 2, 4, 1, 2)

	var oidcOwner string
	err := pool.QueryRow(ctx, "SELECT account_id FROM account_identities WHERE issuer=$1 AND subject='42'",
		"https://identity.example.test").Scan(&oidcOwner)
	if err != nil || oidcOwner != other {
		t.Fatalf("existing OIDC owner changed: %q, err=%v", oidcOwner, err)
	}
}

func TestLinkTelegramConcurrentOwnersCannotTransferLink(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool, verifier := openTelegramLaunchTest(t, ctx)
	service := accounts.NewService(pool, nil, "")
	now := telegramTestDBTime(t, ctx, pool)
	type claimant struct {
		owner  string
		token  string
		raw    string
		marker [sha256.Size]byte
	}
	claimants := [...]claimant{{owner: "telegram-owner-a"}, {owner: "telegram-owner-b"}}
	for i := range claimants {
		entry := &claimants[i]
		entry.token = saveTelegramLinkSession(t, ctx, pool, entry.owner, byte(i+1), now, now.Add(time.Hour), false, nil)
		entry.raw, entry.marker = telegramLaunchTestData(now.Unix(), entry.owner)
	}

	type result struct {
		entry claimant
		err   error
	}
	done := make(chan result, len(claimants))
	start := make(chan struct{})
	for _, entry := range claimants {
		go func() {
			<-start
			done <- result{entry, service.LinkTelegram(ctx, entry.token, entry.raw, verifier)}
		}()
	}
	close(start)
	var winner, loser claimant
	for range claimants {
		attempt := <-done
		if attempt.err == nil {
			winner = attempt.entry
		} else {
			expectTelegramLinkDenied(t, attempt.err)
			loser = attempt.entry
		}
	}
	if winner.owner == "" || loser.owner == "" {
		t.Fatal("concurrent launch did not produce one winner and one denied owner")
	}
	expectTelegramLinkOwner(t, pool, winner.owner)
	telegramTestMarker(t, ctx, pool, winner.marker, true)
	telegramTestMarker(t, ctx, pool, loser.marker, false)
	expectTelegramLinkCounts(t, pool, 2, 2, 1, 1)

	// A denied transaction must not use up a fresh launch for the actual owner.
	expectTelegramLinkDenied(t, service.LinkTelegram(ctx, loser.token, loser.raw, verifier))
	if err := service.LinkTelegram(ctx, winner.token, loser.raw, verifier); err != nil {
		t.Fatal(err)
	}
	expectTelegramLinkOwner(t, pool, winner.owner)
	telegramTestMarker(t, ctx, pool, loser.marker, true)
	expectTelegramLinkCounts(t, pool, 2, 2, 1, 2)
}

func TestLinkTelegramObservesRevocationWhileWaitingForSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool, verifier := openTelegramLaunchTest(t, ctx)
	const waiter = "telegram-link-session-revocation"
	service := telegramLinkTestService(t, ctx, pool, waiter)
	now := telegramTestDBTime(t, ctx, pool)
	token := saveTelegramLinkSession(t, ctx, pool, "telegram-session-to-revoke", 1, now, now.Add(time.Hour), false, nil)
	digest := sha256.Sum256([]byte(token))
	raw, marker := telegramLaunchTestData(now.Unix(), "revocation-wait")

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "UPDATE account_sessions SET revoked_at=clock_timestamp() WHERE token_hash=$1", digest[:]); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- service.LinkTelegram(ctx, token, raw, verifier)
	}()
	waitForBlockedQuery(t, ctx, pool, waiter, "FROM account_sessions")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	expectTelegramLinkDenied(t, <-done)
	telegramTestMarker(t, ctx, pool, marker, false)
	expectTelegramLinkCounts(t, pool, 1, 1, 0, 0)
}

func TestLinkTelegramRollsBackWhenSessionExpiresWhileWaitingForIdentity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	pool, verifier := openTelegramLaunchTest(t, ctx)
	const waiter = "telegram-link-identity-waiter"
	service := telegramLinkTestService(t, ctx, pool, waiter)
	const owner = "telegram-expiring-session-owner"
	now := telegramTestDBTime(t, ctx, pool)
	expiresAt := now.Add(3 * time.Second)
	token := saveTelegramLinkSession(t, ctx, pool, owner, 1, now, expiresAt, false, nil)
	raw, marker := telegramLaunchTestData(now.Unix(), "identity-wait")

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id)
		VALUES ('telegram-mini-app', '42', $1)`, owner); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- service.LinkTelegram(ctx, token, raw, verifier)
	}()
	waitForBlockedQuery(t, ctx, pool, waiter, "INSERT INTO account_identities")
	if _, err := pool.Exec(ctx, "SELECT pg_sleep_until($1)", expiresAt.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	expectTelegramLinkDenied(t, <-done)
	telegramTestMarker(t, ctx, pool, marker, false)
	expectTelegramLinkCounts(t, pool, 1, 1, 0, 0)
}

func saveTelegramLinkSession(
	t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	account string, seed byte, now, expiresAt time.Time, development bool, revokedAt *time.Time,
) string {
	t.Helper()
	if err := NewStore(pool).EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	token := telegramLinkToken(seed)
	digest := sha256.Sum256([]byte(token))
	if _, err := pool.Exec(ctx, `INSERT INTO account_sessions
		(token_hash, account_id, is_development, issued_at, expires_at, revoked_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		digest[:], account, development, now.Add(-2*time.Hour), expiresAt, revokedAt); err != nil {
		t.Fatal(err)
	}
	return token
}

func telegramLinkToken(seed byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{seed}, 32))
}

func telegramLinkTestService(t *testing.T, ctx context.Context, pool *pgxpool.Pool, applicationName string) *accounts.Service {
	t.Helper()
	config := pool.Config()
	config.ConnConfig.RuntimeParams["application_name"] = applicationName
	waiter, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(waiter.Close)
	return accounts.NewService(waiter, nil, "")
}

func expectTelegramLinkDenied(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("got %v, want generic authorization error", err)
	}
}

func expectTelegramLinkOwner(t *testing.T, pool *pgxpool.Pool, account string) {
	t.Helper()
	var owner string
	err := pool.QueryRow(t.Context(), `SELECT account_id FROM account_identities
		WHERE issuer='telegram-mini-app' AND subject='42'`).Scan(&owner)
	if err != nil || owner != account {
		t.Fatalf("got Telegram owner %q, want %q (err=%v)", owner, account, err)
	}
}

func expectTelegramLinkCounts(t *testing.T, pool *pgxpool.Pool, accounts, sessions, identities, launches int) {
	t.Helper()
	var rows [4]int
	err := pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM accounts), (SELECT count(*) FROM account_sessions),
		(SELECT count(*) FROM account_identities WHERE issuer='telegram-mini-app'), (SELECT count(*) FROM telegram_launches)`).
		Scan(&rows[0], &rows[1], &rows[2], &rows[3])
	want := [4]int{accounts, sessions, identities, launches}
	if err != nil || rows != want {
		t.Fatalf("account/session/identity/launch counts %v, want %v (err=%v)", rows, want, err)
	}
}
