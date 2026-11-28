package habits_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"lately/internal/habits"
)

const (
	firstCompletionID  = "a2345678-1234-4abc-8def-1234567890ab"
	secondCompletionID = "b2345678-1234-4abc-8def-1234567890ab"
	thirdCompletionID  = "c2345678-1234-4abc-8def-1234567890ab"
)

func TestHabitCompletionsAndDailyProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	config := habitDatabase(t, ctx)
	pool := openPool(t, ctx, config)
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	reading := createHabit(t, ctx, store, owner, "Чтение")
	walking := createHabit(t, ctx, store, owner, "Прогулка")
	otherReading := createHabit(t, ctx, store, other, "Чтение")
	const (
		firstDay   = "2026-11-27"
		secondDay  = "2026-11-28"
		removedDay = "2026-11-30"
	)
	for _, setting := range []struct {
		day  string
		goal *int
	}{{firstDay, new(1)}, {secondDay, new(3)}, {removedDay, nil}} {
		if err := store.SetGoal(ctx, owner, reading.ID, setting.day, setting.goal); err != nil {
			t.Fatal(err)
		}
	}
	expectProgress(t, ctx, store, owner, reading.ID, secondDay, habits.Progress{Goal: new(3)})
	expectProgress(t, ctx, store, owner, walking.ID, secondDay, habits.Progress{})
	for _, completion := range []struct{ day, key string }{
		{firstDay, firstCompletionID}, {firstDay, secondCompletionID}, {secondDay, thirdCompletionID},
		{removedDay, "d2345678-1234-4abc-8def-1234567890ab"},
	} {
		created, err := store.RecordCompletion(ctx, owner, reading.ID, completion.day, completion.key)
		if !created || err != nil {
			t.Fatalf("record completion on %s: created=%v, error=%v", completion.day, created, err)
		}
	}
	for _, target := range []struct{ account, habitID string }{{owner, walking.ID}, {other, otherReading.ID}} {
		created, err := store.RecordCompletion(ctx, target.account, target.habitID, firstDay, firstCompletionID)
		if !created || err != nil {
			t.Fatalf("reuse key for a different habit: created=%v, error=%v", created, err)
		}
		expectProgress(t, ctx, store, target.account, target.habitID, firstDay, habits.Progress{CompletedCount: 1})
	}
	for _, target := range []struct{ account, habitID string }{
		{other, reading.ID}, {owner, otherReading.ID}, {owner, "12345678-1234-4abc-8def-123456789abc"},
	} {
		created, err := store.RecordCompletion(ctx, target.account, target.habitID, firstDay, firstCompletionID)
		if created || !errors.Is(err, habits.ErrNotFound) {
			t.Fatalf("record for inaccessible habit: created=%v, error=%v", created, err)
		}
		if _, err := store.DailyProgress(ctx, target.account, target.habitID, firstDay); !errors.Is(err, habits.ErrNotFound) {
			t.Fatalf("progress for inaccessible habit returned %v", err)
		}
	}

	pool.Close()
	store = habits.NewStore(openPool(t, ctx, config))
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{strings.ToUpper(firstCompletionID), secondCompletionID} {
		if created, err := store.RecordCompletion(ctx, owner, reading.ID, firstDay, key); created || err != nil {
			t.Fatalf("repeat on original day: created=%v, error=%v", created, err)
		}
	}
	if created, err := store.RecordCompletion(ctx, owner, reading.ID, secondDay, firstCompletionID); created ||
		!errors.Is(err, habits.ErrCompletionConflict) {
		t.Fatalf("repeat on different day: created=%v, error=%v", created, err)
	}
	expectProgress(t, ctx, store, owner, reading.ID, "2026-11-26", habits.Progress{})
	expectProgress(t, ctx, store, owner, reading.ID, firstDay, habits.Progress{CompletedCount: 2, Goal: new(1)})
	expectProgress(t, ctx, store, owner, reading.ID, secondDay, habits.Progress{CompletedCount: 1, Goal: new(3)})
	expectProgress(t, ctx, store, owner, reading.ID, "2026-11-29", habits.Progress{Goal: new(3)})
	expectProgress(t, ctx, store, owner, reading.ID, removedDay, habits.Progress{CompletedCount: 1})
}

func TestConcurrentCompletionRetries(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	config := habitDatabase(t, ctx)
	pool := openPool(t, ctx, config)
	seedAccounts(t, ctx, pool)
	store := habits.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	otherStore := habits.NewStore(openPool(t, ctx, config))
	habit := createHabit(t, ctx, store, owner, "Чтение")
	const day = "2026-11-27"

	type result struct {
		key     string
		created bool
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 4)
	for _, instance := range []*habits.Store{store, otherStore} {
		for _, key := range []string{firstCompletionID, secondCompletionID} {
			go func() {
				<-start
				created, err := instance.RecordCompletion(ctx, owner, habit.ID, day, key)
				results <- result{key: key, created: created, err: err}
			}()
		}
	}
	close(start)
	insertions := make(map[string]int)
	for range 4 {
		select {
		case received := <-results:
			if received.err != nil {
				t.Fatal(received.err)
			}
			if received.created {
				insertions[received.key]++
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if insertions[firstCompletionID] != 1 || insertions[secondCompletionID] != 1 {
		t.Fatalf("want exactly one insertion per concurrent key, got %v", insertions)
	}
	expectProgress(t, ctx, otherStore, owner, habit.ID, day, habits.Progress{CompletedCount: 2})
}

func TestCompletionValidatesInputs(t *testing.T) {
	store := habits.NewStore(nil)
	ctx := t.Context()
	const habitID = "12345678-1234-4abc-8def-123456789abc"
	for _, key := range []string{"", "not-a-uuid", strings.ReplaceAll(firstCompletionID, "-", "/")} {
		if created, err := store.RecordCompletion(ctx, owner, habitID, "2026-11-27", key); created ||
			!errors.Is(err, habits.ErrInvalidCompletionID) {
			t.Errorf("invalid completion ID: created=%v, error=%v", created, err)
		}
	}
	if created, err := store.RecordCompletion(ctx, owner, habitID, "0000-01-01", firstCompletionID); created ||
		!errors.Is(err, habits.ErrInvalidDay) {
		t.Errorf("invalid completion day: created=%v, error=%v", created, err)
	}
	if _, err := store.DailyProgress(ctx, owner, habitID, "2026-02-29"); !errors.Is(err, habits.ErrInvalidDay) {
		t.Errorf("invalid progress day returned %v", err)
	}
}

func expectProgress(t *testing.T, ctx context.Context, store *habits.Store, account, habitID, day string, want habits.Progress) {
	t.Helper()
	got, err := store.DailyProgress(ctx, account, habitID, day)
	if err != nil {
		t.Fatalf("read daily progress for %s: %v", day, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected daily progress for %s: completed=%d, want %d, goal matches=%t",
			day, got.CompletedCount, want.CompletedCount, reflect.DeepEqual(got.Goal, want.Goal))
	}
}
