package habits_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"testing"
	"time"

	"lately/internal/habits"
)

func openPeriodProgressStore(t *testing.T, ctx context.Context) *habits.Store {
	t.Helper()
	pool := openPool(t, ctx, habitDatabase(t, ctx))
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestWeeklyProgressHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store := openPeriodProgressStore(t, ctx)
	reading := createHabit(t, ctx, store, owner, "Чтение")
	for _, setting := range []struct {
		day  string
		goal *int
	}{
		{"2024-12-30", new(1)},
		{"2025-01-01", new(2)},
		{"2025-01-03", nil},
	} {
		if err := store.SetGoal(ctx, owner, reading.ID, setting.day, setting.goal); err != nil {
			t.Fatal(err)
		}
	}
	for i, day := range []string{
		"2024-12-29",
		"2024-12-30", "2024-12-30", "2024-12-30",
		"2025-01-01",
		"2025-01-02", "2025-01-02",
		"2025-01-03",
		"2025-01-06",
	} {
		key := fmt.Sprintf("a2345678-1234-4abc-8def-%012x", i+1)
		if created, err := store.RecordCompletion(ctx, owner, reading.ID, day, key); !created || err != nil {
			t.Fatalf("record completion on %s: created=%v, err=%v", day, created, err)
		}
	}
	expectWeeklyProgress(t, ctx, store, reading.ID, []habits.WeekProgress{
		{WeekStart: "2024-12-23", FirstDay: "2024-12-29", LastDay: "2024-12-29", CompletedCount: 1},
		{
			WeekStart: "2024-12-30", FirstDay: "2024-12-30", LastDay: "2025-01-05",
			CompletedCount: 7, GoalTotal: big.NewInt(6), DaysWithGoal: 4, DaysMeetingGoal: 2,
		},
		{WeekStart: "2025-01-06", FirstDay: "2025-01-06", LastDay: "2025-01-06", CompletedCount: 1},
	})
	expectWeeklyProgress(t, ctx, store, reading.ID, []habits.WeekProgress{{
		WeekStart: "2024-12-30", FirstDay: "2024-12-30", LastDay: "2024-12-31",
		CompletedCount: 3, GoalTotal: big.NewInt(2), DaysWithGoal: 2, DaysMeetingGoal: 1,
	}})
	expectWeeklyProgress(t, ctx, store, reading.ID, []habits.WeekProgress{{
		WeekStart: "2024-12-30", FirstDay: "2025-01-01", LastDay: "2025-01-03",
		CompletedCount: 4, GoalTotal: big.NewInt(4), DaysWithGoal: 2, DaysMeetingGoal: 1,
	}})

	compound := createCompound(t, ctx, store, owner, "2025-01-04", "Утро", "Вечер")
	for _, mark := range []struct {
		day  string
		part int
	}{{"2025-01-04", 0}, {"2025-01-05", 0}, {"2025-01-05", 1}} {
		if created, err := store.RecordPartCompletion(ctx, owner, compound.ID, compound.Parts[mark.part].ID, mark.day); !created || err != nil {
			t.Fatalf("record part on %s: created=%v, err=%v", mark.day, created, err)
		}
	}
	expectWeeklyProgress(t, ctx, store, compound.ID, []habits.WeekProgress{
		{
			WeekStart: "2024-12-30", FirstDay: "2025-01-03", LastDay: "2025-01-05",
			CompletedCount: 3, GoalTotal: big.NewInt(4), DaysWithGoal: 2, DaysMeetingGoal: 1,
		},
		{WeekStart: "2025-01-06", FirstDay: "2025-01-06", LastDay: "2025-01-06", GoalTotal: big.NewInt(2), DaysWithGoal: 1},
	})
}

func TestWeeklyProgressGoalTotalExceedsInt64(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store := openPeriodProgressStore(t, ctx)
	habit := createHabit(t, ctx, store, owner, "Чтение")
	if err := store.SetGoal(ctx, owner, habit.ID, "2025-01-03", new(math.MaxInt)); err != nil {
		t.Fatal(err)
	}
	goal := big.NewInt(math.MaxInt)
	expectWeeklyProgress(t, ctx, store, habit.ID, []habits.WeekProgress{
		{
			WeekStart: "2024-12-30", FirstDay: "2025-01-03", LastDay: "2025-01-05",
			GoalTotal: new(big.Int).Mul(goal, big.NewInt(3)), DaysWithGoal: 3,
		},
		{WeekStart: "2025-01-06", FirstDay: "2025-01-06", LastDay: "2025-01-06", GoalTotal: goal, DaysWithGoal: 1},
	})
}

func TestWeeklyProgressBoundsAndOwnership(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store := openPeriodProgressStore(t, ctx)
	habit := createHabit(t, ctx, store, owner, "Прогулка")
	const first = "2024-01-01"
	const last = "2024-12-31"
	year, err := store.WeeklyProgress(ctx, owner, habit.ID, first, last)
	if err != nil || len(year) != 53 {
		t.Fatalf("leap year returned %d weeks, err=%v", len(year), err)
	}
	if year[0] != (habits.WeekProgress{WeekStart: first, FirstDay: first, LastDay: "2024-01-07"}) ||
		year[52] != (habits.WeekProgress{WeekStart: "2024-12-30", FirstDay: "2024-12-30", LastDay: last}) {
		t.Fatalf("unexpected year bounds: %+v, %+v", year[0], year[52])
	}
	expectWeeklyProgress(t, ctx, store, habit.ID, []habits.WeekProgress{{WeekStart: "2024-02-26", FirstDay: "2024-02-29", LastDay: "2024-02-29"}})
	for _, test := range []struct {
		account, id, firstDay, lastDay string
		want                           error
	}{
		{owner, habit.ID, first, "2025-01-01", habits.ErrInvalidRange},
		{owner, habit.ID, last, first, habits.ErrInvalidRange},
		{owner, habit.ID, first, "2024-02-30", habits.ErrInvalidDay},
		{other, habit.ID, first, last, habits.ErrNotFound},
		{owner, "00000000-0000-0000-0000-000000000001", first, last, habits.ErrNotFound},
	} {
		got, err := store.WeeklyProgress(ctx, test.account, test.id, test.firstDay, test.lastDay)
		if got != nil || !errors.Is(err, test.want) {
			t.Fatalf("range %s to %s for %s / %s = %+v, err=%v, want %v", test.firstDay, test.lastDay, test.account, test.id, got, err, test.want)
		}
	}
}

func expectWeeklyProgress(t *testing.T, ctx context.Context, store *habits.Store, habitID string, want []habits.WeekProgress) {
	t.Helper()
	got, err := store.WeeklyProgress(ctx, owner, habitID, want[0].FirstDay, want[len(want)-1].LastDay)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("weekly progress = %+v, err=%v, want %+v", got, err, want)
	}
}
