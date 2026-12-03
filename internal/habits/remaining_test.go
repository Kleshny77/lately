package habits_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"lately/internal/habits"
)

func TestRemainingHabitsFollowDailyGoalsAndParts(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := openPool(t, ctx, habitDatabase(t, ctx))
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const (
		before = "2026-11-27"
		day    = "2026-11-28"
		next   = "2026-11-29"
	)
	vitamins := createHabit(t, ctx, store, owner, "Витамины")
	met := createHabit(t, ctx, store, owner, "Чтение")
	exceeded := createHabit(t, ctx, store, owner, "Прогулка")
	withoutGoal := createHabit(t, ctx, store, owner, "Заметки")
	if _, err := pool.Exec(ctx, `INSERT INTO habits (account_id, id, name) VALUES ($1, $2, 'Other vitamins')`, other, vitamins.ID); err != nil {
		t.Fatal(err)
	}
	for _, setting := range []struct {
		account, habitID, day string
		goal                  int
	}{
		{owner, vitamins.ID, day, 2},
		{owner, vitamins.ID, next, 3},
		{owner, met.ID, day, 1},
		{owner, exceeded.ID, day, 1},
		{other, vitamins.ID, day, 9},
	} {
		if err := store.SetGoal(ctx, setting.account, setting.habitID, setting.day, &setting.goal); err != nil {
			t.Fatal(err)
		}
	}
	for _, mark := range []struct{ account, habitID, completionID string }{
		{owner, vitamins.ID, firstCompletionID},
		{owner, met.ID, firstCompletionID},
		{owner, exceeded.ID, firstCompletionID},
		{owner, exceeded.ID, secondCompletionID},
		{owner, withoutGoal.ID, firstCompletionID},
		{other, vitamins.ID, firstCompletionID},
		{other, vitamins.ID, secondCompletionID},
	} {
		if created, err := store.RecordCompletion(ctx, mark.account, mark.habitID, day, mark.completionID); !created || err != nil {
			t.Fatalf("record completion for %s: created=%v, err=%v", mark.habitID, created, err)
		}
	}
	teeth, err := store.CreateCompoundHabit(ctx, owner, "Уход", day, []string{"Утро", "После еды", "Вечер"})
	if err != nil {
		t.Fatal(err)
	}
	createCompound(t, ctx, store, owner, next, "Подготовить", "Закончить")
	if created, err := store.RecordPartCompletion(ctx, owner, teeth.ID, teeth.Parts[0].ID, day); !created || err != nil {
		t.Fatalf("mark morning: created=%v, err=%v", created, err)
	}

	earlier, err := store.RemainingForDay(ctx, owner, before, nil, habits.MaxHabitListLimit)
	if err != nil || earlier.Date != before || earlier.Habits == nil || len(earlier.Habits) != 0 || earlier.NextAfter != nil {
		t.Fatalf("before goals and compound start: %+v, err=%v", earlier, err)
	}
	remaining, err := store.RemainingForDay(ctx, owner, day, nil, habits.MaxHabitListLimit)
	if err != nil || remaining.Date != day || len(remaining.Habits) != 2 || remaining.NextAfter != nil {
		t.Fatalf("remaining on %s: %+v, err=%v", day, remaining, err)
	}
	byID := make(map[string]habits.RemainingHabit, len(remaining.Habits))
	for _, entry := range remaining.Habits {
		byID[entry.ID] = entry
	}
	if entry := byID[vitamins.ID]; entry.Kind != "simple" || entry.Name != vitamins.Name || entry.RemainingCount != 1 || len(entry.Parts) != 0 {
		t.Fatalf("remaining vitamins: %+v", entry)
	}
	wantParts := []habits.RemainingHabitPart{
		{ID: teeth.Parts[1].ID, Name: teeth.Parts[1].Name},
		{ID: teeth.Parts[2].ID, Name: teeth.Parts[2].Name},
	}
	if entry := byID[teeth.ID]; entry.Kind != "compound" || entry.Name != teeth.Name || entry.RemainingCount != 2 || !slices.Equal(entry.Parts, wantParts) {
		t.Fatalf("remaining ordered habit parts: %+v, want %+v", entry, wantParts)
	}

	foreign, err := store.RemainingForDay(ctx, other, day, nil, habits.MaxHabitListLimit)
	if err != nil || len(foreign.Habits) != 1 || foreign.Habits[0].Name != "Other vitamins" || foreign.Habits[0].RemainingCount != 7 {
		t.Fatalf("other account remaining: %+v, err=%v", foreign, err)
	}
	if created, err := store.RecordCompletion(ctx, owner, vitamins.ID, day, secondCompletionID); !created || err != nil {
		t.Fatalf("meet vitamins goal: created=%v, err=%v", created, err)
	}
	for _, part := range teeth.Parts[1:] {
		if created, err := store.RecordPartCompletion(ctx, owner, teeth.ID, part.ID, day); !created || err != nil {
			t.Fatalf("mark %s: created=%v, err=%v", part.Name, created, err)
		}
	}
	finished, err := store.RemainingForDay(ctx, owner, day, nil, habits.MaxHabitListLimit)
	if err != nil || finished.Habits == nil || len(finished.Habits) != 0 || finished.NextAfter != nil {
		t.Fatalf("after ordinary marks: %+v, err=%v", finished, err)
	}
}

func TestRemainingHabitsPagesAfterFiltering(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store := openPeriodProgressStore(t, ctx)
	const (
		day       = "2024-02-29"
		firstID   = "00000000-0000-0000-0000-000000000001"
		skippedID = "00000000-0000-0000-0000-000000000002"
		lastID    = "00000000-0000-0000-0000-000000000003"
	)
	for _, id := range []string{lastID, skippedID, firstID} {
		if _, created, err := store.CreateHabitWithID(ctx, owner, id, id); !created || err != nil {
			t.Fatalf("create habit %s: created=%v, err=%v", id, created, err)
		}
		if err := store.SetGoal(ctx, owner, id, day, new(1)); err != nil {
			t.Fatal(err)
		}
	}
	if created, err := store.RecordCompletion(ctx, owner, skippedID, day, firstCompletionID); !created || err != nil {
		t.Fatalf("meet skipped goal: created=%v, err=%v", created, err)
	}
	first, err := store.RemainingForDay(ctx, owner, day, nil, 1)
	if err != nil || len(first.Habits) != 1 || first.Habits[0].ID != firstID || first.NextAfter == nil || *first.NextAfter != firstID {
		t.Fatalf("first page: %+v, err=%v", first, err)
	}
	last, err := store.RemainingForDay(ctx, owner, day, first.NextAfter, 1)
	if err != nil || len(last.Habits) != 1 || last.Habits[0].ID != lastID || last.NextAfter != nil {
		t.Fatalf("last page: %+v, err=%v", last, err)
	}
	for _, test := range []struct {
		day   string
		after *string
		limit int
		want  error
	}{
		{"2025-02-29", nil, 1, habits.ErrInvalidDay},
		{day, new("bad-cursor"), 1, habits.ErrInvalidHabitID},
		{day, nil, 0, habits.ErrInvalidHabitListLimit},
		{day, nil, habits.MaxHabitListLimit + 1, habits.ErrInvalidHabitListLimit},
	} {
		if _, err := store.RemainingForDay(ctx, owner, test.day, test.after, test.limit); !errors.Is(err, test.want) {
			t.Fatalf("RemainingForDay(%q, %v, %d): err=%v, want %v", test.day, test.after, test.limit, err, test.want)
		}
	}
}
