package habits_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"lately/internal/habits"
)

func TestCompoundHabitCreateRollsBackWhenAPartInsertFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := openPool(t, ctx, habitDatabase(t, ctx))
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE habit_parts
		ADD CONSTRAINT rejection_fixture CHECK (name <> 'Rejected part')`); err != nil {
		t.Fatal(err)
	}
	const id = "a2345678-1234-4abc-8def-1234567890ab"
	const day = "2024-02-29"
	habit, created, err := store.CreateCompoundHabitWithID(ctx, owner, id, "Уход", day, []string{"Утро", "Rejected part"})
	var pgErr *pgconn.PgError
	if created || habit.ID != "" || !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "rejection_fixture" {
		t.Fatalf("expected failed part insert: %+v, created=%t, err=%v", habit, created, err)
	}
	if progress, err := store.CompoundProgress(ctx, owner, id, day); !errors.Is(err, habits.ErrNotFound) {
		t.Fatalf("habit survived rollback: %+v, err=%v", progress, err)
	}
	var partCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM habit_parts WHERE account_id = $1 AND habit_id = $2`, owner, id).Scan(&partCount); err != nil {
		t.Fatal(err)
	}
	if partCount != 0 {
		t.Fatalf("%d parts survived rollback", partCount)
	}
	habit, created, err = store.CreateCompoundHabitWithID(ctx, owner, id, "Уход", day, []string{"Утро", "Вечер"})
	if err != nil || !created || habit.ID != id || len(habit.Parts) != 2 ||
		habit.Parts[0].Name != "Утро" || habit.Parts[1].Name != "Вечер" {
		t.Fatalf("creation with the same ID after rollback: %+v, created=%t, err=%v", habit, created, err)
	}
}
