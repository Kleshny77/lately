package habits_test

import (
	"context"
	"errors"
	"math"
	"math/big"
	"reflect"
	"testing"
	"time"

	"lately/internal/habits"
)

func TestMonthlyProgressHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store := openPeriodProgressStore(t, ctx)
	habit := createHabit(t, ctx, store, owner, "Чтение")
	for _, setting := range []struct {
		day  string
		goal *int
	}{
		{"2024-02-28", new(1)},
		{"2024-03-02", new(2)},
		{"2024-03-04", nil},
	} {
		if err := store.SetGoal(ctx, owner, habit.ID, setting.day, setting.goal); err != nil {
			t.Fatal(err)
		}
	}
	for _, mark := range []struct{ day, key string }{
		{"2024-02-29", firstCompletionID},
		{"2024-03-02", secondCompletionID},
		{"2024-03-02", thirdCompletionID},
		{"2024-03-02", "d2345678-1234-4abc-8def-1234567890ab"},
		{"2024-03-04", "e2345678-1234-4abc-8def-1234567890ab"},
	} {
		if created, err := store.RecordCompletion(ctx, owner, habit.ID, mark.day, mark.key); !created || err != nil {
			t.Fatalf("record completion on %s: created=%v, err=%v", mark.day, created, err)
		}
	}
	expectMonthlyProgress(t, ctx, store, habit.ID, []habits.MonthProgress{
		{
			MonthStart: "2024-02-01", FirstDay: "2024-02-29", LastDay: "2024-02-29",
			CompletedCount: 1, GoalTotal: big.NewInt(1), DaysWithGoal: 1, DaysMeetingGoal: 1,
		},
		{MonthStart: "2024-03-01", FirstDay: "2024-03-01", LastDay: "2024-03-01", GoalTotal: big.NewInt(1), DaysWithGoal: 1},
	})
	expectWeeklyProgress(t, ctx, store, habit.ID, []habits.WeekProgress{{
		WeekStart: "2024-02-26", FirstDay: "2024-02-29", LastDay: "2024-03-01",
		CompletedCount: 1, GoalTotal: big.NewInt(2), DaysWithGoal: 2, DaysMeetingGoal: 1,
	}})
	expectMonthlyProgress(t, ctx, store, habit.ID, []habits.MonthProgress{
		{
			MonthStart: "2024-02-01", FirstDay: "2024-02-28", LastDay: "2024-02-29",
			CompletedCount: 1, GoalTotal: big.NewInt(2), DaysWithGoal: 2, DaysMeetingGoal: 1,
		},
		{
			MonthStart: "2024-03-01", FirstDay: "2024-03-01", LastDay: "2024-03-04",
			CompletedCount: 4, GoalTotal: big.NewInt(5), DaysWithGoal: 3, DaysMeetingGoal: 1,
		},
	})
	expectMonthlyProgress(t, ctx, store, habit.ID, []habits.MonthProgress{{
		MonthStart: "2024-03-01", FirstDay: "2024-03-04", LastDay: "2024-03-04", CompletedCount: 1,
	}})
}

func TestMonthlyProgressForCompoundHabit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store := openPeriodProgressStore(t, ctx)
	habit := createCompound(t, ctx, store, owner, "2024-03-01", "Утро", "Вечер")
	for _, mark := range []struct {
		day  string
		part int
	}{{"2024-03-01", 0}, {"2024-03-02", 0}, {"2024-03-02", 1}} {
		if created, err := store.RecordPartCompletion(ctx, owner, habit.ID, habit.Parts[mark.part].ID, mark.day); !created || err != nil {
			t.Fatalf("record part on %s: created=%v, err=%v", mark.day, created, err)
		}
	}
	expectMonthlyProgress(t, ctx, store, habit.ID, []habits.MonthProgress{
		{MonthStart: "2024-02-01", FirstDay: "2024-02-29", LastDay: "2024-02-29"},
		{
			MonthStart: "2024-03-01", FirstDay: "2024-03-01", LastDay: "2024-03-03",
			CompletedCount: 3, GoalTotal: big.NewInt(6), DaysWithGoal: 3, DaysMeetingGoal: 1,
		},
	})
}

func TestMonthlyProgressGoalTotalKeepsPrecision(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store := openPeriodProgressStore(t, ctx)
	habit := createHabit(t, ctx, store, owner, "Прогулка")
	if err := store.SetGoal(ctx, owner, habit.ID, "2024-02-27", new(math.MaxInt)); err != nil {
		t.Fatal(err)
	}
	daily := big.NewInt(math.MaxInt)
	expectMonthlyProgress(t, ctx, store, habit.ID, []habits.MonthProgress{
		{
			MonthStart: "2024-02-01", FirstDay: "2024-02-27", LastDay: "2024-02-29",
			GoalTotal: new(big.Int).Mul(daily, big.NewInt(3)), DaysWithGoal: 3,
		},
		{MonthStart: "2024-03-01", FirstDay: "2024-03-01", LastDay: "2024-03-01", GoalTotal: daily, DaysWithGoal: 1},
	})
}

func TestMonthlyProgressBoundsAndOwnership(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store := openPeriodProgressStore(t, ctx)
	habit := createHabit(t, ctx, store, owner, "Прогулка")
	if created, err := store.RecordCompletion(ctx, owner, habit.ID, "2024-02-29", firstCompletionID); !created || err != nil {
		t.Fatalf("record completion without goal: created=%v, err=%v", created, err)
	}
	year := make([]habits.MonthProgress, 12)
	for index := range year {
		first := time.Date(2024, time.Month(index+1), 1, 0, 0, 0, 0, time.UTC)
		last := first.AddDate(0, 1, -1)
		year[index] = habits.MonthProgress{
			MonthStart: first.Format(time.DateOnly), FirstDay: first.Format(time.DateOnly), LastDay: last.Format(time.DateOnly),
		}
	}
	year[1].CompletedCount = 1
	expectMonthlyProgress(t, ctx, store, habit.ID, year)
	expectMonthlyProgress(t, ctx, store, habit.ID, []habits.MonthProgress{
		{MonthStart: "2024-12-01", FirstDay: "2024-12-31", LastDay: "2024-12-31"},
		{MonthStart: "2025-01-01", FirstDay: "2025-01-01", LastDay: "2025-01-02"},
	})
	for _, test := range []struct {
		account, id, firstDay, lastDay string
		want                           error
	}{
		{owner, habit.ID, "2024-01-01", "2025-01-01", habits.ErrInvalidRange},
		{owner, habit.ID, "2024-12-01", "2024-01-01", habits.ErrInvalidRange},
		{owner, habit.ID, "2023-02-29", "2023-03-01", habits.ErrInvalidDay},
		{other, habit.ID, "2024-01-01", "2024-12-31", habits.ErrNotFound},
		{owner, "00000000-0000-0000-0000-000000000001", "2024-01-01", "2024-12-31", habits.ErrNotFound},
	} {
		got, err := store.MonthlyProgress(ctx, test.account, test.id, test.firstDay, test.lastDay)
		if got != nil || !errors.Is(err, test.want) {
			t.Fatalf("range %s to %s for %s / %s = %+v, err=%v, want %v", test.firstDay, test.lastDay, test.account, test.id, got, err, test.want)
		}
	}
}

func expectMonthlyProgress(t *testing.T, ctx context.Context, store *habits.Store, habitID string, want []habits.MonthProgress) {
	t.Helper()
	got, err := store.MonthlyProgress(ctx, owner, habitID, want[0].FirstDay, want[len(want)-1].LastDay)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("monthly progress = %+v, err=%v, want %+v", got, err, want)
	}
}
