package mcpauth_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"reflect"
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
