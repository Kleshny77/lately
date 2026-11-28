package habits_test

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"lately/internal/habits"
	"lately/internal/nutrition"
)

const (
	owner = "synthetic-habit-owner"
	other = "synthetic-other-account"
)

func habitDatabase(t *testing.T, ctx context.Context) *pgxpool.Config {
	t.Helper()
	dsn := os.Getenv("DAILY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("DAILY_TEST_DATABASE_URL is required for PostgreSQL integration")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin := openPool(t, ctx, config)
	schema := "habits_test_" + strings.ToLower(rand.Text())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.Exec(cleanup, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	config.ConnConfig.RuntimeParams["search_path"] = schema
	config.MaxConns = max(config.MaxConns, 3)
	return config
}

func openPool(t *testing.T, ctx context.Context, config *pgxpool.Config) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.NewWithConfig(ctx, config.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func seedAccounts(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	store := nutrition.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{owner, other} {
		if err := store.EnsureAccount(ctx, account); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHabitGoalHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	config := habitDatabase(t, ctx)
	pool := openPool(t, ctx, config)
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	reading := createHabit(t, ctx, store, owner, "  Чтение\t")
	walking := createHabit(t, ctx, store, owner, "Прогулка")
	otherReading := createHabit(t, ctx, store, other, "Чтение")
	if reading.Name != "Чтение" {
		t.Fatalf("unexpected normalized habit name: %q", reading.Name)
	}
	const (
		yesterday = "2026-11-27"
		today     = "2026-11-28"
		removed   = "2026-11-30"
	)
	expectGoal(t, ctx, store, owner, reading.ID, today, nil)
	for _, setting := range []struct {
		day   string
		value *int
	}{{yesterday, new(1)}, {today, new(3)}, {today, new(2)}, {removed, nil}} {
		if err := store.SetGoal(ctx, owner, reading.ID, setting.day, setting.value); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetGoal(ctx, owner, reading.ID, today, new(9)); !errors.Is(err, habits.ErrRetroactiveGoal) {
		t.Fatalf("update to older day returned %v", err)
	}
	if err := store.SetGoal(ctx, owner, reading.ID, "2026-11-29", nil); !errors.Is(err, habits.ErrRetroactiveGoal) {
		t.Fatalf("insert before removal returned %v", err)
	}
	if err := store.SetGoal(ctx, owner, walking.ID, today, new(5)); err != nil {
		t.Fatal(err)
	}
	large := int(^uint(0) >> 1)
	if err := store.SetGoal(ctx, other, otherReading.ID, today, &large); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		account string
		habitID string
	}{{other, reading.ID}, {owner, otherReading.ID}, {owner, "12345678-1234-4abc-8def-123456789abc"}} {
		if err := store.SetGoal(ctx, test.account, test.habitID, removed, new(9)); !errors.Is(err, habits.ErrNotFound) {
			t.Fatalf("write to inaccessible habit returned %v", err)
		}
		if _, err := store.GoalAsOf(ctx, test.account, test.habitID, today); !errors.Is(err, habits.ErrNotFound) {
			t.Fatalf("read of inaccessible habit returned %v", err)
		}
	}

	pool.Close()
	store = habits.NewStore(openPool(t, ctx, config))
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	expectGoal(t, ctx, store, owner, reading.ID, "2026-11-26", nil)
	expectGoal(t, ctx, store, owner, reading.ID, yesterday, new(1))
	expectGoal(t, ctx, store, owner, reading.ID, today, new(2))
	expectGoal(t, ctx, store, owner, reading.ID, "2026-11-29", new(2))
	expectGoal(t, ctx, store, owner, reading.ID, removed, nil)
	expectGoal(t, ctx, store, owner, reading.ID, "2026-12-01", nil)
	expectGoal(t, ctx, store, owner, walking.ID, removed, new(5))
	expectGoal(t, ctx, store, other, otherReading.ID, removed, &large)
}

func TestHabitGoalValidatesInputs(t *testing.T) {
	// Invalid arguments must return before touching PostgreSQL.
	store := habits.NewStore(nil)
	ctx := t.Context()
	const id = "12345678-1234-4abc-8def-123456789abc"
	for _, day := range []string{"", "0000-01-01", "2026-2-03", "2026-02-29", "2026-11-28T00:00:00Z"} {
		if err := store.SetGoal(ctx, owner, id, day, nil); !errors.Is(err, habits.ErrInvalidDay) {
			t.Errorf("set goal for %q returned %v", day, err)
		}
		if _, err := store.GoalAsOf(ctx, owner, id, day); !errors.Is(err, habits.ErrInvalidDay) {
			t.Errorf("read goal for %q returned %v", day, err)
		}
	}
	for _, value := range []int{-1, 0} {
		if err := store.SetGoal(ctx, owner, id, "2026-11-28", &value); !errors.Is(err, habits.ErrInvalidGoal) {
			t.Errorf("set goal to %d returned %v", value, err)
		}
	}
	if _, err := store.GoalAsOf(ctx, owner, "bad-id", "2026-11-28"); !errors.Is(err, habits.ErrNotFound) {
		t.Errorf("read with invalid habit ID returned %v", err)
	}
	for _, name := range []string{"\t", "Чтение\x00", "\xff", strings.Repeat("я", 161)} {
		if _, err := store.CreateHabit(ctx, owner, name); !errors.Is(err, habits.ErrInvalidName) {
			t.Errorf("create with invalid name returned %v", err)
		}
	}
}

func TestWaitingGoalWriterSeesTheLatestCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := openPool(t, ctx, habitDatabase(t, ctx))
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	habit := createHabit(t, ctx, store, owner, "Чтение")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	var blocker int32
	if err := tx.QueryRow(ctx, `
		SELECT pg_backend_pid() FROM habits WHERE account_id = $1 AND id = $2::uuid FOR UPDATE`,
		owner, habit.ID).Scan(&blocker); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO habit_daily_goals (account_id, habit_id, effective_date, times_per_day)
		VALUES ($1, $2::uuid, DATE '2026-11-28', 2)`, owner, habit.ID); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() { result <- store.SetGoal(ctx, owner, habit.ID, "2026-11-27", new(1)) }()
	waitContext, stopWaiting := context.WithTimeout(ctx, 5*time.Second)
	defer stopWaiting()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		if err := pool.QueryRow(waitContext, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND $1::integer = ANY(pg_blocking_pids(pid))
			)`, blocker).Scan(&waiting); err != nil {
			t.Fatalf("observe the waiting writer: %v", err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("older writer returned before the lock was released: %v", err)
		case <-waitContext.Done():
			t.Fatal("older writer did not wait for the habit lock")
		case <-ticker.C:
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, habits.ErrRetroactiveGoal) {
			t.Fatalf("waiting writer returned %v after a newer setting committed", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	expectGoal(t, ctx, store, owner, habit.ID, "2026-11-27", nil)
	expectGoal(t, ctx, store, owner, habit.ID, "2026-11-28", new(2))
}

func createHabit(t *testing.T, ctx context.Context, store *habits.Store, account, name string) habits.Habit {
	t.Helper()
	habit, err := store.CreateHabit(ctx, account, name)
	if err != nil || habit.ID == "" {
		t.Fatalf("create habit: %+v, %v", habit, err)
	}
	return habit
}

func expectGoal(t *testing.T, ctx context.Context, store *habits.Store, account, id, day string, want *int) {
	t.Helper()
	got, err := store.GoalAsOf(ctx, account, id, day)
	if err != nil {
		t.Fatalf("read goal for %s: %v", day, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected goal for %s", day)
	}
}
