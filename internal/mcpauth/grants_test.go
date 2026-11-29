package mcpauth_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"lately/internal/mcpauth"
	"lately/internal/nutrition"
)

func openGrantTestPool(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DAILY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("DAILY_TEST_DATABASE_URL is required for PostgreSQL tests")
	}
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	var suffix [8]byte
	rand.Read(suffix[:])
	schema := fmt.Sprintf("mcp_grants_%x", suffix)
	schemaIdentifier := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schemaIdentifier); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.Exec(cleanup, "DROP SCHEMA "+schemaIdentifier+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestMCPGrantLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := openGrantTestPool(t, ctx)
	meals := nutrition.NewStore(pool)
	if err := meals.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	const owner = "synthetic-account-a"
	const anotherAccount = "synthetic-account-b"
	binding := mcpauth.GrantBinding{
		Issuer: "https://issuer.example.test/realms/pilot", Subject: "synthetic-subject-a",
		ClientID: "pilot-client-a", Resource: "https://mcp.example.test/mcp",
	}
	anotherBinding := binding
	anotherBinding.Subject = "synthetic-subject-b"
	for accountID, subject := range map[string]string{owner: binding.Subject, anotherAccount: anotherBinding.Subject} {
		if err := meals.EnsureAccount(ctx, accountID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id)
			VALUES ($1, $2, $3)`, binding.Issuer, subject, accountID); err != nil {
			t.Fatal(err)
		}
	}

	input := nutrition.CreateMeal{Name: "Synthetic meal", Date: "2026-11-24", Grams: 56}
	meal, err := meals.Create(ctx, owner, "before-grants", input)
	if err != nil {
		t.Fatal(err)
	}
	initialSnapshot, err := meals.Snapshot(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}

	grants := mcpauth.NewGrantStore(pool)
	checkGrant := func(grant mcpauth.Grant, err error, account string, scopes []string) {
		t.Helper()
		if err != nil || grant.AccountID != account || !reflect.DeepEqual(grant.Scopes, scopes) {
			t.Fatalf("grant account=%q scopes=%v error=%v, want %q %v", grant.AccountID, grant.Scopes, err, account, scopes)
		}
	}
	checkDenied := func(grant mcpauth.Grant, err, want error) {
		t.Helper()
		if !errors.Is(err, want) || grant.AccountID != "" || len(grant.Scopes) != 0 {
			t.Fatalf("grant=%+v error=%v, want no principal and %v", grant, err, want)
		}
	}
	both := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite}
	read := []string{mcpauth.ScopeRead}
	write := []string{mcpauth.ScopeWrite}
	principal := mcpauth.Principal{Issuer: binding.Issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: both}
	unrelated := principal
	unrelated.Subject = anotherBinding.Subject

	grant, err := grants.Resolve(ctx, binding.Resource, principal)
	checkDenied(grant, err, mcpauth.ErrGrantDenied)
	if err := grants.Revoke(ctx, owner, binding); !errors.Is(err, mcpauth.ErrGrantDenied) {
		t.Fatalf("revocation before grant: %v", err)
	}
	grant, err = grants.Set(ctx, anotherAccount, binding, both)
	checkDenied(grant, err, mcpauth.ErrGrantDenied)
	for _, scopes := range [][]string{nil, {"profile"}, {mcpauth.ScopeRead, mcpauth.ScopeRead}} {
		grant, err = grants.Set(ctx, owner, binding, scopes)
		checkDenied(grant, err, mcpauth.ErrInvalidGrantScopes)
	}

	grant, err = grants.Set(ctx, owner, binding, []string{mcpauth.ScopeWrite, mcpauth.ScopeRead})
	checkGrant(grant, err, owner, both)
	grant, err = grants.Set(ctx, owner, binding, both)
	checkGrant(grant, err, owner, both)
	grant, err = grants.Set(ctx, anotherAccount, anotherBinding, read)
	checkDenied(grant, err, mcpauth.ErrGrantDenied)
	if err := grants.Revoke(ctx, anotherAccount, binding); !errors.Is(err, mcpauth.ErrGrantDenied) {
		t.Fatalf("another account revoked an owner's grant: %v", err)
	}
	grant, err = grants.Resolve(ctx, binding.Resource, unrelated)
	checkDenied(grant, err, mcpauth.ErrGrantDenied)
	grant, err = grants.Resolve(ctx, "https://another.example.test/mcp", principal)
	checkDenied(grant, err, mcpauth.ErrGrantDenied)

	reader := principal
	reader.Scopes = read
	grant, err = grants.Resolve(ctx, binding.Resource, reader)
	checkGrant(grant, err, owner, read)
	unscoped := principal
	unscoped.Scopes = nil
	grant, err = grants.Resolve(ctx, binding.Resource, unscoped)
	checkDenied(grant, err, mcpauth.ErrInsufficientGrantScope)

	grant, err = grants.Set(ctx, owner, binding, read)
	checkGrant(grant, err, owner, read)
	grant, err = grants.Set(ctx, owner, binding, both)
	checkDenied(grant, err, mcpauth.ErrGrantDenied)
	grant, err = grants.Resolve(ctx, binding.Resource, principal)
	checkGrant(grant, err, owner, read)
	writer := principal
	writer.Scopes = write
	grant, err = grants.Resolve(ctx, binding.Resource, writer)
	checkDenied(grant, err, mcpauth.ErrInsufficientGrantScope)

	if err := grants.Revoke(ctx, owner, binding); err != nil {
		t.Fatal(err)
	}
	var revokedAt time.Time
	if err := pool.QueryRow(ctx, `SELECT revoked_at FROM mcp_grants WHERE issuer = $1 AND client_id = $2`,
		binding.Issuer, binding.ClientID).Scan(&revokedAt); err != nil || revokedAt.IsZero() {
		t.Fatalf("revocation not persisted: time=%v err=%v", revokedAt, err)
	}
	if err := grants.Revoke(ctx, owner, binding); err != nil {
		t.Fatal(err)
	}
	var repeatedRevocation time.Time
	if err := pool.QueryRow(ctx, `SELECT revoked_at FROM mcp_grants WHERE issuer = $1 AND client_id = $2`,
		binding.Issuer, binding.ClientID).Scan(&repeatedRevocation); err != nil || !repeatedRevocation.Equal(revokedAt) {
		t.Fatalf("repeated revocation changed timestamp: time=%v err=%v", repeatedRevocation, err)
	}
	grant, err = grants.Resolve(ctx, binding.Resource, principal)
	checkDenied(grant, err, mcpauth.ErrGrantRevoked)
	grant, err = grants.Resolve(ctx, binding.Resource, unrelated)
	checkDenied(grant, err, mcpauth.ErrGrantDenied)
	grant, err = grants.Set(ctx, owner, binding, read)
	checkDenied(grant, err, mcpauth.ErrGrantDenied)
	grant, err = grants.Set(ctx, anotherAccount, anotherBinding, read)
	checkDenied(grant, err, mcpauth.ErrGrantDenied)

	replacement := binding
	replacement.ClientID = "pilot-client-b"
	grant, err = grants.Set(ctx, owner, replacement, write)
	checkGrant(grant, err, owner, write)
	grant, err = grants.Resolve(ctx, binding.Resource, principal)
	checkDenied(grant, err, mcpauth.ErrGrantRevoked)

	snapshot, err := meals.Snapshot(ctx, owner)
	if err != nil || !reflect.DeepEqual(snapshot, initialSnapshot) || !reflect.DeepEqual(snapshot.Meals, []nutrition.Meal{meal}) {
		t.Fatalf("grant operations changed meals or sync cursor: snapshot=%+v err=%v", snapshot, err)
	}
}

func TestMCPInventoryGrantIsIndependentAndCanOnlyNarrow(t *testing.T) {
	ctx := t.Context()
	pool := openGrantTestPool(t, ctx)
	store := nutrition.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const owner = "inventory-grant-owner"
	if err := store.EnsureAccount(ctx, owner); err != nil {
		t.Fatal(err)
	}
	binding := mcpauth.GrantBinding{Issuer: "https://issuer.example.test", Subject: "owner-subject",
		ClientID: "inventory-client", Resource: "https://mcp.example.test/mcp"}
	if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`,
		binding.Issuer, binding.Subject, owner); err != nil {
		t.Fatal(err)
	}
	grants := mcpauth.NewGrantStore(pool)
	all := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	principal := mcpauth.Principal{Issuer: binding.Issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: all}
	grant, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeInventoryWrite, mcpauth.ScopeWrite, mcpauth.ScopeRead})
	if err != nil || !reflect.DeepEqual(grant.Scopes, all) {
		t.Fatalf("initial grant %+v: %v", grant, err)
	}
	principal.Scopes = []string{mcpauth.ScopeInventoryWrite}
	grant, err = grants.Resolve(ctx, binding.Resource, principal)
	if err != nil || !reflect.DeepEqual(grant.Scopes, principal.Scopes) {
		t.Fatalf("inventory-only token %+v: %v", grant, err)
	}
	if _, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeRead, mcpauth.ScopeWrite}); err != nil {
		t.Fatal(err)
	}
	if _, err := grants.Resolve(ctx, binding.Resource, principal); !errors.Is(err, mcpauth.ErrInsufficientGrantScope) {
		t.Fatalf("removed inventory permission still effective: %v", err)
	}
	if _, err := grants.Set(ctx, owner, binding, all); !errors.Is(err, mcpauth.ErrGrantDenied) {
		t.Fatalf("inventory permission widened: %v", err)
	}
	inventoryBinding := binding
	inventoryBinding.ClientID = "inventory-only-client"
	if _, err := grants.Set(ctx, owner, inventoryBinding, []string{mcpauth.ScopeInventoryWrite}); err != nil {
		t.Fatal(err)
	}
	principal.ClientID = inventoryBinding.ClientID
	principal.Scopes = []string{mcpauth.ScopeRead, mcpauth.ScopeWrite}
	if _, err := grants.Resolve(ctx, inventoryBinding.Resource, principal); !errors.Is(err, mcpauth.ErrInsufficientGrantScope) {
		t.Fatalf("meal-only token acquired inventory permission: %v", err)
	}
	principal.Scopes = all
	grant, err = grants.Resolve(ctx, inventoryBinding.Resource, principal)
	if err != nil || !reflect.DeepEqual(grant.Scopes, []string{mcpauth.ScopeInventoryWrite}) {
		t.Fatalf("inventory-only grant %+v: %v", grant, err)
	}
	principal.Subject = "different-subject"
	if _, err := grants.Resolve(ctx, inventoryBinding.Resource, principal); !errors.Is(err, mcpauth.ErrGrantDenied) {
		t.Fatalf("foreign subject acquired inventory permission: %v", err)
	}
	principal.Subject = binding.Subject
	if err := grants.Revoke(ctx, owner, inventoryBinding); err != nil {
		t.Fatal(err)
	}
	if _, err := grants.Resolve(ctx, inventoryBinding.Resource, principal); !errors.Is(err, mcpauth.ErrGrantRevoked) {
		t.Fatalf("inventory permission survived revocation: %v", err)
	}
	if _, err := grants.Set(ctx, owner, inventoryBinding, []string{mcpauth.ScopeInventoryWrite}); !errors.Is(err, mcpauth.ErrGrantDenied) {
		t.Fatalf("revoked inventory permission restored: %v", err)
	}
	for _, scopes := range [][]string{{mcpauth.ScopeInventoryWrite, mcpauth.ScopeInventoryWrite},
		{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite, "profile"}} {
		if _, err := grants.Set(ctx, owner, binding, scopes); !errors.Is(err, mcpauth.ErrInvalidGrantScopes) {
			t.Fatalf("invalid inventory scopes accepted: %v", err)
		}
	}
}

func TestMCPDiaryGrantScopesAndRevocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := openGrantTestPool(t, ctx)
	if err := nutrition.NewStore(pool).Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const owner, other = "diary-grant-owner", "diary-grant-other-owner"
	binding := mcpauth.GrantBinding{Issuer: "https://issuer.example.test", Subject: "diary-owner",
		ClientID: "diary-client", Resource: "https://mcp.example.test/mcp"}
	sibling := binding
	sibling.ClientID = "sibling-client"
	otherBinding := binding
	otherBinding.Subject, otherBinding.ClientID = "other-owner", "other-owner-client"
	for account, identity := range map[string]mcpauth.GrantBinding{owner: binding, other: otherBinding} {
		if _, err := pool.Exec(ctx, `INSERT INTO accounts (id) VALUES ($1)`, account); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO account_identities (issuer, subject, account_id) VALUES ($1,$2,$3)`,
			identity.Issuer, identity.Subject, account); err != nil {
			t.Fatal(err)
		}
	}

	grants := mcpauth.NewGrantStore(pool)
	off, events, transcript := mcpauth.DiaryAccessOff, mcpauth.DiaryAccessEvents, mcpauth.DiaryAccessTranscript
	if err := grants.SetDiaryAccess(ctx, owner, binding, transcript); !errors.Is(err, mcpauth.ErrGrantDenied) {
		t.Fatalf("diary update created a grant: %v", err)
	}
	allLegacy := []string{mcpauth.ScopeRead, mcpauth.ScopeWrite, mcpauth.ScopeInventoryWrite}
	for _, item := range []struct {
		account string
		binding mcpauth.GrantBinding
	}{{owner, binding}, {owner, sibling}, {other, otherBinding}} {
		if _, err := grants.Set(ctx, item.account, item.binding, allLegacy); err != nil {
			t.Fatal(err)
		}
	}
	wrongResource := binding
	wrongResource.Resource = "https://other.example.test/mcp"
	for _, item := range []struct {
		account string
		binding mcpauth.GrantBinding
	}{{other, binding}, {owner, otherBinding}, {owner, wrongResource}} {
		if err := grants.SetDiaryAccess(ctx, item.account, item.binding, transcript); !errors.Is(err, mcpauth.ErrGrantDenied) {
			t.Fatalf("unexpected grant update for a mismatched binding: %v", err)
		}
	}
	if err := grants.SetDiaryAccess(ctx, owner, binding, "all"); !errors.Is(err, mcpauth.ErrInvalidDiaryAccess) {
		t.Fatalf("unexpected enum validation: %v", err)
	}
	if _, err := grants.Set(ctx, owner, binding, []string{mcpauth.ScopeDiaryRead}); !errors.Is(err, mcpauth.ErrInvalidGrantScopes) {
		t.Fatalf("legacy route accepted diary scope: %v", err)
	}

	both := []string{mcpauth.ScopeDiaryRead, mcpauth.ScopeDiaryTranscriptRead}
	rawBoth := strings.Join(both, " ")
	resolve := func(binding mcpauth.GrantBinding, scopes []string) (mcpauth.Grant, error) {
		return grants.Resolve(ctx, binding.Resource, mcpauth.Principal{
			Issuer: binding.Issuer, Subject: binding.Subject, ClientID: binding.ClientID, Scopes: scopes,
		})
	}
	checkScopes := func(binding mcpauth.GrantBinding, account string, incoming, expected []string) {
		t.Helper()
		got, err := resolve(binding, incoming)
		if err != nil || got.AccountID != account || !reflect.DeepEqual(got.Scopes, expected) {
			t.Fatalf("Resolve(%q) = %+v, %v; want %q %v", incoming, got, err, account, expected)
		}
	}
	allScopes := slices.Concat(allLegacy, both)
	checkScopes(binding, owner, allScopes, allLegacy)
	for _, level := range []mcpauth.DiaryAccess{transcript, events, off} {
		if err := grants.SetDiaryAccess(ctx, owner, binding, level); err != nil {
			t.Fatal(err)
		}
		for _, test := range []struct {
			raw      string
			expected []string
		}{
			{"", nil},
			{mcpauth.ScopeDiaryTranscriptRead, nil},
			{mcpauth.ScopeDiaryRead, both[:1]},
			{rawBoth, both},
		} {
			expected := test.expected
			switch level {
			case off:
				expected = nil
			case events:
				if len(expected) > 1 {
					expected = expected[:1]
				}
			}
			checkScopes(binding, owner, slices.Concat(allLegacy, strings.Fields(test.raw)), slices.Concat(allLegacy, expected))
		}
	}
	if err := grants.SetDiaryAccess(ctx, owner, binding, transcript); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		account string
		binding mcpauth.GrantBinding
	}{{owner, sibling}, {other, otherBinding}} {
		checkScopes(item.binding, item.account, allScopes, allLegacy)
	}
	if _, err := grants.Set(ctx, owner, binding, allLegacy[:1]); err != nil {
		t.Fatal(err)
	}
	checkScopes(binding, owner, both, both)
	checkScopes(binding, owner, allScopes, slices.Concat(allLegacy[:1], both))

	// Hold the revoking transaction so the level change sees the older row
	// and then must recheck the revocation after waiting for the row lock.
	revoking, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer revoking.Rollback(ctx)
	if _, err := revoking.Exec(ctx, `UPDATE mcp_grants SET revoked_at=clock_timestamp()
		WHERE issuer=$1 AND client_id=$2`, binding.Issuer, binding.ClientID); err != nil {
		t.Fatal(err)
	}
	updated := make(chan error, 1)
	go func() { updated <- grants.SetDiaryAccess(ctx, owner, binding, events) }()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type='Lock' AND $1 = ANY(pg_blocking_pids(pid)))`,
			int32(revoking.Conn().PgConn().PID())).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-updated:
			t.Fatalf("level update did not wait for revocation: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for the concurrent diary update")
		case <-ticker.C:
		}
	}
	if err := revoking.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-updated; !errors.Is(err, mcpauth.ErrGrantDenied) {
		t.Fatalf("waiting level update passed revocation: %v", err)
	}
	if _, err := resolve(binding, allScopes); !errors.Is(err, mcpauth.ErrGrantRevoked) {
		t.Fatalf("revoked grant still resolves: %v", err)
	}
	var level mcpauth.DiaryAccess
	if err := pool.QueryRow(ctx, `SELECT diary_access FROM mcp_grants WHERE issuer=$1 AND client_id=$2`,
		binding.Issuer, binding.ClientID).Scan(&level); err != nil || level != transcript {
		t.Fatalf("concurrent update changed revoked grant level: %q, %v", level, err)
	}
}
