package habits_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"lately/internal/habits"
)

func TestProgressRangeHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := openPool(t, ctx, habitDatabase(t, ctx))
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	reading := createHabit(t, ctx, store, owner, "Чтение")
	for _, setting := range []struct {
		day  string
		goal *int
	}{
		{"2023-12-31", new(1)},
		{"2024-01-02", new(2)},
		{"2024-01-04", nil},
	} {
		if err := store.SetGoal(ctx, owner, reading.ID, setting.day, setting.goal); err != nil {
			t.Fatal(err)
		}
	}
	for _, completion := range []struct{ day, key string }{
		{"2024-01-01", firstCompletionID},
		{"2024-01-03", secondCompletionID},
		{"2024-01-03", thirdCompletionID},
		{"2024-01-03", "d2345678-1234-4abc-8def-1234567890ab"},
		{"2024-01-04", "e2345678-1234-4abc-8def-1234567890ab"},
	} {
		if created, err := store.RecordCompletion(ctx, owner, reading.ID, completion.day, completion.key); !created || err != nil {
			t.Fatalf("record completion: created=%v, err=%v", created, err)
		}
	}
	// Habit IDs are unique inside an account. A same-ID habit in another account
	// must not supply either a goal or a completion.
	if _, err := pool.Exec(ctx, `INSERT INTO habits (account_id, id, name) VALUES ($1, $2, 'Other reading')`, other, reading.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.SetGoal(ctx, other, reading.ID, "2023-12-30", new(9)); err != nil {
		t.Fatal(err)
	}
	if created, err := store.RecordCompletion(ctx, other, reading.ID, "2023-12-31", firstCompletionID); !created || err != nil {
		t.Fatalf("record another account's completion: created=%v, err=%v", created, err)
	}

	expectProgressRange(t, ctx, store, reading.ID, []habits.DatedProgress{
		{Day: "2023-12-30"},
		{Day: "2023-12-31", Progress: habits.Progress{Goal: new(1)}},
		{Day: "2024-01-01", Progress: habits.Progress{CompletedCount: 1, Goal: new(1)}},
		{Day: "2024-01-02", Progress: habits.Progress{Goal: new(2)}},
		{Day: "2024-01-03", Progress: habits.Progress{CompletedCount: 3, Goal: new(2)}},
		{Day: "2024-01-04", Progress: habits.Progress{CompletedCount: 1}},
	})

	compound := createCompound(t, ctx, store, owner, "2024-02-29", "Утро", "Вечер")
	if created, err := store.RecordPartCompletion(ctx, owner, compound.ID, compound.Parts[1].ID, "2024-02-29"); !created || err != nil {
		t.Fatalf("record part completion: created=%v, err=%v", created, err)
	}
	expectProgressRange(t, ctx, store, compound.ID, []habits.DatedProgress{
		{Day: "2024-02-28"},
		{Day: "2024-02-29", Progress: habits.Progress{CompletedCount: 1, Goal: new(2)}},
		{Day: "2024-03-01", Progress: habits.Progress{Goal: new(2)}},
	})
}

func expectProgressRange(t *testing.T, ctx context.Context, store *habits.Store, habitID string, want []habits.DatedProgress) {
	t.Helper()
	got, err := store.ProgressRange(ctx, owner, habitID, want[0].Day, want[len(want)-1].Day)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("progress range = %+v, err=%v, want %+v", got, err, want)
	}
	for _, entry := range got {
		expectProgress(t, ctx, store, owner, habitID, entry.Day, entry.Progress)
		expectGoal(t, ctx, store, owner, habitID, entry.Day, entry.Goal)
	}
}

func TestProgressRangeBoundsAndOwnership(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	config := habitDatabase(t, ctx)
	config.ConnConfig.RuntimeParams["timezone"] = "America/New_York"
	pool := openPool(t, ctx, config)
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	habit := createHabit(t, ctx, store, owner, "Прогулка")
	const first = "2024-01-01"
	history, err := store.ProgressRange(ctx, owner, habit.ID, first, "2024-12-31")
	if err != nil || len(history) != 366 {
		t.Fatalf("366-day range returned %d entries and error %v", len(history), err)
	}
	day := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, entry := range history {
		if want := (habits.DatedProgress{Day: day.Format(time.DateOnly)}); entry != want {
			t.Fatalf("range entry = %+v, want %+v", entry, want)
		}
		day = day.AddDate(0, 0, 1)
	}
	expectProgressRange(t, ctx, store, habit.ID, []habits.DatedProgress{{Day: "9999-12-31"}})

	for _, test := range []struct {
		account, id, first, last string
		want                     error
	}{
		{owner, habit.ID, first, "2025-01-01", habits.ErrInvalidRange},
		{owner, habit.ID, "2024-01-02", first, habits.ErrInvalidRange},
		{owner, habit.ID, "2023-02-29", first, habits.ErrInvalidDay},
		{owner, habit.ID, first, "2024-1-02", habits.ErrInvalidDay},
		{owner, habit.ID, "0000-12-31", first, habits.ErrInvalidDay},
		{other, habit.ID, first, first, habits.ErrNotFound},
		{owner, "00000000-0000-0000-0000-000000000001", first, first, habits.ErrNotFound},
		{owner, "invalid-id", first, first, habits.ErrNotFound},
	} {
		got, err := store.ProgressRange(ctx, test.account, test.id, test.first, test.last)
		if got != nil || !errors.Is(err, test.want) {
			t.Fatalf("range %q to %q for %q / %q = %+v, err=%v, want %v", test.first, test.last, test.account, test.id, got, err, test.want)
		}
	}
}
