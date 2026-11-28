package habits_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"lately/internal/habits"
)

func TestCompoundHabitProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	config := habitDatabase(t, ctx)
	pool := openPool(t, ctx, config)
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const (
		before = "2026-11-27"
		start  = "2026-11-28"
		next   = "2026-11-29"
	)
	simple := createHabit(t, ctx, store, owner, "Чтение")
	if err := store.SetGoal(ctx, owner, simple.ID, start, new(1)); err != nil {
		t.Fatal(err)
	}
	if created, err := store.RecordCompletion(ctx, owner, simple.ID, start, firstCompletionID); !created || err != nil {
		t.Fatalf("record simple completion: created=%t, err=%v", created, err)
	}
	h := createCompound(t, ctx, store, owner, start, "  Утро\t", "Вечер")
	if h.Name != "Уход" || h.StartDay != start || h.Parts[0].Name != "Утро" || h.Parts[1].Name != "Вечер" {
		t.Fatalf("unexpected compound habit: %+v", h)
	}
	foreign := createCompound(t, ctx, store, other, start, "Утро", "Вечер")
	different := createCompound(t, ctx, store, owner, start, "Подготовить", "Закончить")

	check := func(day string, count int64, goal *int, morning, evening bool) {
		t.Helper()
		want := habits.CompoundProgress{
			Progress: habits.Progress{CompletedCount: count, Goal: goal},
			Parts: []habits.PartProgress{
				{Part: h.Parts[0], Completed: morning}, {Part: h.Parts[1], Completed: evening},
			},
		}
		got, err := store.CompoundProgress(ctx, owner, h.ID, day)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected compound progress for %s: %+v, err=%v", day, got, err)
		}
		expectProgress(t, ctx, store, owner, h.ID, day, want.Progress)
		expectGoal(t, ctx, store, owner, h.ID, day, goal)
	}
	check(before, 0, nil, false, false)
	check(start, 0, new(2), false, false)
	for _, attempt := range []struct {
		account string
		habitID string
		partID  string
		day     string
		err     error
	}{
		{owner, h.ID, h.Parts[0].ID, before, habits.ErrBeforeCompoundStart},
		{other, h.ID, h.Parts[0].ID, start, habits.ErrNotFound},
		{owner, h.ID, foreign.Parts[0].ID, start, habits.ErrNotFound},
		{owner, h.ID, different.Parts[0].ID, start, habits.ErrNotFound},
		{owner, h.ID, "bad-part-id", start, habits.ErrNotFound},
	} {
		created, err := store.RecordPartCompletion(ctx, attempt.account, attempt.habitID, attempt.partID, attempt.day)
		if created || !errors.Is(err, attempt.err) {
			t.Fatalf("invalid part mark: created=%t, err=%v; want %v", created, err, attempt.err)
		}
	}
	if _, err := store.CompoundProgress(ctx, other, h.ID, start); !errors.Is(err, habits.ErrNotFound) {
		t.Fatalf("read foreign compound habit: %v", err)
	}
	if _, err := store.CompoundProgress(ctx, owner, simple.ID, start); !errors.Is(err, habits.ErrNotCompoundHabit) {
		t.Fatalf("read simple habit as compound: %v", err)
	}
	if err := store.SetGoal(ctx, owner, h.ID, start, nil); !errors.Is(err, habits.ErrCompoundHabit) {
		t.Fatalf("set simple goal on compound habit: %v", err)
	}
	if created, err := store.RecordCompletion(ctx, owner, h.ID, start, firstCompletionID); created ||
		!errors.Is(err, habits.ErrCompoundHabit) {
		t.Fatalf("record simple completion on compound habit: created=%t, err=%v", created, err)
	}

	for _, want := range []bool{true, false} {
		if created, err := store.RecordPartCompletion(ctx, owner, h.ID, h.Parts[0].ID, start); created != want || err != nil {
			t.Fatalf("mark first part: created=%t, err=%v", created, err)
		}
		check(start, 1, new(2), true, false)
	}
	if created, err := store.RecordPartCompletion(ctx, owner, h.ID, h.Parts[1].ID, start); !created || err != nil {
		t.Fatalf("mark second part: created=%t, err=%v", created, err)
	}
	check(start, 2, new(2), true, true)
	check(next, 0, new(2), false, false)

	pool.Close()
	store = habits.NewStore(openPool(t, ctx, config))
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	check(start, 2, new(2), true, true)
	check(before, 0, nil, false, false)
	expectProgress(t, ctx, store, owner, simple.ID, start, habits.Progress{CompletedCount: 1, Goal: new(1)})
}

func TestCompoundHabitCreationRejectsInvalidPartsAtomically(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := openPool(t, ctx, habitDatabase(t, ctx))
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, parts := range [][]string{{}, {"Утро"}, {"Утро", "  Утро  "}, {"Утро", "\u00a0"}} {
		if _, err := store.CreateCompoundHabit(ctx, owner, "Уход", "2026-11-28", parts); !errors.Is(err, habits.ErrInvalidParts) {
			t.Fatalf("invalid parts returned %v", err)
		}
	}
	if _, err := store.CreateCompoundHabit(ctx, owner, "Уход", "0000-01-01", []string{"Утро", "Вечер"}); !errors.Is(err, habits.ErrInvalidDay) {
		t.Fatalf("invalid start day returned %v", err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE habit_parts ADD CONSTRAINT rejected_part_for_test CHECK (name <> 'Запрет')`); err != nil {
		t.Fatal(err)
	}
	h, err := store.CreateCompoundHabit(ctx, owner, "Уход", "2026-11-28", []string{"Утро", "Запрет"})
	if err == nil || h.ID != "" {
		t.Fatalf("failed part insert returned a habit: %+v, err=%v", h, err)
	}
	var habitCount, partCount int
	if err := pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM habits), (SELECT count(*) FROM habit_parts)`).Scan(&habitCount, &partCount); err != nil {
		t.Fatal(err)
	}
	if habitCount != 0 || partCount != 0 {
		t.Fatalf("failed creation left %d habits and %d parts", habitCount, partCount)
	}
}

func TestConcurrentPartCompletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	config := habitDatabase(t, ctx)
	pool := openPool(t, ctx, config)
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const day = "2026-11-28"
	h := createCompound(t, ctx, store, owner, day, "Утро", "Вечер")
	second := habits.NewStore(openPool(t, ctx, config))

	type result struct {
		created bool
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, instance := range []*habits.Store{store, second} {
		go func() {
			<-start
			created, err := instance.RecordPartCompletion(ctx, owner, h.ID, h.Parts[0].ID, day)
			results <- result{created: created, err: err}
		}()
	}
	close(start)
	insertions := 0
	for range 2 {
		select {
		case result := <-results:
			if result.err != nil {
				t.Fatal(result.err)
			}
			if result.created {
				insertions++
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if insertions != 1 {
		t.Fatalf("concurrent marks created %d rows, want one", insertions)
	}
	expectProgress(t, ctx, second, owner, h.ID, day, habits.Progress{CompletedCount: 1, Goal: new(2)})
}

func createCompound(t *testing.T, ctx context.Context, store *habits.Store, account, day string, names ...string) habits.CompoundHabit {
	t.Helper()
	h, err := store.CreateCompoundHabit(ctx, account, "Уход", day, names)
	if err != nil || h.ID == "" || len(h.Parts) != len(names) || len(h.Parts) != 2 {
		t.Fatalf("create compound habit: %+v, err=%v", h, err)
	}
	if h.Parts[0].ID == "" || h.Parts[1].ID == "" || h.Parts[0].ID == h.Parts[1].ID {
		t.Fatalf("missing or duplicate part IDs: %+v", h.Parts)
	}
	return h
}
