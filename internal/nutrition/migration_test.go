package nutrition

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
)

func TestUpgradeFromInitialSchema(t *testing.T) {
	dsn := os.Getenv("DAILY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("DAILY_TEST_DATABASE_URL is required for migration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	var suffix [8]byte
	rand.Read(suffix[:])
	schema := fmt.Sprintf("migration_%x", suffix)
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

	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(initialSchema)
	exec(`CREATE TABLE schema_migrations (version integer PRIMARY KEY);
		INSERT INTO schema_migrations (version) VALUES (1)`)
	store := NewStore(pool)
	const account = "existing-owner"
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	protein := 12500
	input := CreateMeal{Name: "Test meal", Date: "2026-11-24", Grams: 56, ProteinMgPer100g: &protein}
	original, err := store.Create(ctx, account, "first", input)
	if err != nil {
		t.Fatal(err)
	}

	// Fail at the last statement group of v2, after it created other tables.
	exec(`CREATE TABLE account_sessions (test_clash boolean)`)
	if err := store.Migrate(ctx); err == nil {
		t.Fatal("expected migration to fail")
	}
	var version int
	var identityTableExists, challengeTableExists bool
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations),
		to_regclass('account_identities') IS NOT NULL, to_regclass('login_challenges') IS NOT NULL`).
		Scan(&version, &identityTableExists, &challengeTableExists)
	if err != nil || version != 1 || identityTableExists || challengeTableExists {
		t.Fatalf("partial migration: version=%d identities=%t challenges=%t error=%v",
			version, identityTableExists, challengeTableExists, err)
	}
	exec(`DROP TABLE account_sessions`)

	results := make(chan error, 2)
	for range 2 {
		go func() { results <- store.Migrate(ctx) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	err = pool.QueryRow(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version)
	if err != nil || version != 2 {
		t.Fatalf("migration did not reach v2: version=%d error=%v", version, err)
	}
	replayed, err := store.Create(ctx, account, "first", input)
	if err != nil || !reflect.DeepEqual(replayed, original) {
		t.Fatalf("v1 command replay changed: result=%+v error=%v", replayed, err)
	}
	history, err := store.History(ctx, account, original.ID)
	if err != nil || len(history) != 1 || !reflect.DeepEqual(history[0], original) {
		t.Fatalf("v1 meal history changed: history=%+v error=%v", history, err)
	}
	if _, err := store.Meal(ctx, "another-owner", original.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("v1 meal is available to another owner: %v", err)
	}
}
