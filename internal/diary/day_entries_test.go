package diary_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"lately/internal/diary"
)

func TestDayEntriesPagesPreserveContentAndScope(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	config, pool := diaryDatabase(t, ctx)
	store := diary.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	first := diary.Entry{
		ID: "0a000000-1234-4abc-8def-1234567890ab", Date: day, Transcript: "  Гулял ☀️.\r\nЧитал.  ",
		Events: []string{" Гулял ", "Читал\n«Книгу».", " Гулял "},
	}
	middle := diary.Entry{
		ID: "0c000000-1234-4abc-8def-1234567890ab", Date: day, Transcript: "  Без событий.\n", Events: []string{},
	}
	last := diary.Entry{
		ID: "f0000000-1234-4abc-8def-1234567890ab", Date: day, Transcript: "Последний", Events: []string{"Вечер"},
	}
	otherDate := diary.Entry{
		ID: "0d000000-1234-4abc-8def-1234567890ab", Date: "2024-03-01", Transcript: "Следующий день", Events: []string{},
	}
	otherAccount := diary.Entry{
		ID: first.ID, Date: day, Transcript: "Тот же UUID в другом аккаунте", Events: []string{"Другая запись"},
	}
	otherAccountCursor := diary.Entry{
		ID: "0b000000-1234-4abc-8def-1234567890ab", Date: day, Transcript: "Позиция другого аккаунта", Events: []string{},
	}
	for _, entry := range []diary.Entry{last, middle, otherDate, first} {
		input := entry
		if len(entry.Events) == 0 {
			input.Events = nil
		}
		wantDiaryRecord(t, ctx, store, owner, input, entry, true)
	}
	wantDiaryRecord(t, ctx, store, other, otherAccount, otherAccount, true)
	wantDiaryRecord(t, ctx, store, other, otherAccountCursor, otherAccountCursor, true)

	pool.Close()
	store = diary.NewStore(openDiaryPool(t, ctx, config))
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	check := func(account, date string, after *string, limit int, entries []diary.Entry, next *string) diary.DayEntriesPage {
		t.Helper()
		want := diary.DayEntriesPage{Entries: entries, NextAfter: next}
		got, err := store.DayEntries(ctx, account, date, after, limit)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("day page = %+v, err=%v, want %+v", got, err, want)
		}
		return got
	}
	page := check(owner, day, nil, 2, []diary.Entry{first, middle}, new(middle.ID))
	check(owner, day, new(strings.ToUpper(*page.NextAfter)), 2, []diary.Entry{last}, nil)
	check(owner, day, new(last.ID), 2, []diary.Entry{}, nil)
	check(owner, day, nil, 3, []diary.Entry{first, middle, last}, nil)
	check(owner, day, new(otherAccountCursor.ID), 2, []diary.Entry{middle, last}, nil)
	check(owner, day, new(otherDate.ID), 1, []diary.Entry{last}, nil)
	check(owner, otherDate.Date, nil, 100, []diary.Entry{otherDate}, nil)
	check(owner, "2024-03-02", nil, 1, []diary.Entry{}, nil)
	check(other, day, nil, 2, []diary.Entry{otherAccount, otherAccountCursor}, nil)
}

func TestDayEntriesRejectsInvalidDateCursorAndLimit(t *testing.T) {
	store := diary.NewStore(nil)
	for _, test := range []struct {
		date  string
		after *string
		limit int
		want  error
	}{
		{day, nil, 0, diary.ErrInvalidDayEntriesLimit},
		{day, nil, 101, diary.ErrInvalidDayEntriesLimit},
		{"2024-2-29", nil, 2, diary.ErrInvalidDate},
		{"2024-02-30", nil, 2, diary.ErrInvalidDate},
		{"0000-01-01", nil, 2, diary.ErrInvalidDate},
		{day, new(""), 2, diary.ErrInvalidID},
		{day, new("not-a-uuid"), 2, diary.ErrInvalidID},
		{day, new(strings.ReplaceAll(id, "-", "")), 2, diary.ErrInvalidID},
	} {
		if _, err := store.DayEntries(t.Context(), owner, test.date, test.after, test.limit); !errors.Is(err, test.want) {
			t.Fatalf("invalid page parameters returned %v, want %v", err, test.want)
		}
	}
}
