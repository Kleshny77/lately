package habits_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"lately/internal/habits"
)

func TestRecordNamedCompletionUsesCallerTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := openPool(t, ctx, habitDatabase(t, ctx))
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	const day = "2026-11-29"
	matched := createHabit(t, ctx, store, owner, "Подъём")
	alternative := createHabit(t, ctx, store, owner, "Подъем")
	otherHabit := createHabit(t, ctx, store, other, "Подъём")
	createHabit(t, ctx, store, other, "Витамины")

	record := func(name, completionID string, wantHabit habits.Habit, wantError error, commit bool) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)

		gotHabit, err := habits.RecordNamedCompletion(ctx, tx, owner, name, day, completionID)
		if !errors.Is(err, wantError) || gotHabit != wantHabit {
			t.Fatalf("record %q: got (%+v, %v), want (%+v, %v)", name, gotHabit, err, wantHabit, wantError)
		}
		if commit {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}

	record(" ПОДЪЁМ ", firstCompletionID, matched, nil, false)
	expectProgress(t, ctx, store, owner, matched.ID, day, habits.Progress{})
	record("подъём", firstCompletionID, matched, nil, true)
	record("подъём", firstCompletionID, matched, nil, true)
	expectProgress(t, ctx, store, owner, matched.ID, day, habits.Progress{CompletedCount: 1})
	expectProgress(t, ctx, store, owner, alternative.ID, day, habits.Progress{})
	expectProgress(t, ctx, store, other, otherHabit.ID, day, habits.Progress{})

	record("витамины", secondCompletionID, habits.Habit{}, habits.ErrNotFound, false)
	parts := []string{"Вода", "Чтение"}
	if _, err := store.CreateCompoundHabit(ctx, owner, "Вечер", day, parts); err != nil {
		t.Fatal(err)
	}
	record("вечер", secondCompletionID, habits.Habit{}, habits.ErrCompoundHabit, false)
	if _, err := store.CreateCompoundHabit(ctx, owner, "ПОДЪЁМ", day, parts); err != nil {
		t.Fatal(err)
	}
	record("подъём", secondCompletionID, habits.Habit{}, habits.ErrHabitNameAmbiguous, false)
	expectProgress(t, ctx, store, owner, matched.ID, day, habits.Progress{CompletedCount: 1})
}
