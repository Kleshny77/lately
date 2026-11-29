package diary_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"lately/internal/diary"
)

func TestDiaryDayTitleTracksConfirmedWritesAndReplays(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	config, pool := diaryDatabase(t, ctx)
	store := diary.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// Seed the same rows as the previous schema before the additive table is installed.
	if _, err := pool.Exec(ctx, "DROP TABLE diary_day_titles"); err != nil {
		t.Fatal(err)
	}
	legacy := diary.Entry{ID: id, Date: day, Transcript: "Исходная расшифровка", Events: []string{"Старое событие"}}
	if _, err := pool.Exec(ctx, `
		INSERT INTO diary_entries (account_id, id, entry_date, transcript, events)
		VALUES ($1, $2::text::uuid, $3::text::date, $4, $5)`,
		owner, legacy.ID, legacy.Date, legacy.Transcript, legacy.Events); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	expectDayTitle(t, ctx, store, owner, day, diary.DayTitle{})
	transcriptOnly := diary.Entry{
		ID: "b2345678-1234-4abc-8def-1234567890ab", Date: "2024-03-01",
		Transcript: "Только расшифровка", Events: []string{},
	}
	wantDiaryRecord(t, ctx, store, owner, transcriptOnly, transcriptOnly, true)
	expectDayTitle(t, ctx, store, owner, transcriptOnly.Date, diary.DayTitle{})

	for _, missing := range []struct{ account, date string }{{other, day}, {owner, "2024-03-02"}} {
		if _, err := store.DayTitle(ctx, missing.account, missing.date); !errors.Is(err, diary.ErrNotFound) {
			t.Fatalf("read missing day: %v", err)
		}
		if _, err := store.SaveManualDayTitle(ctx, missing.account, missing.date, "Название"); !errors.Is(err, diary.ErrNotFound) {
			t.Fatalf("save manual title without an owned day: %v", err)
		}
		if applied, err := store.ApplyAutomaticDayTitle(ctx, missing.account, missing.date, 0, "Название"); applied || !errors.Is(err, diary.ErrNotFound) {
			t.Fatalf("apply automatic title without an owned day: %t, %v", applied, err)
		}
	}
	var titleRows int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM diary_day_titles").Scan(&titleRows); err != nil || titleRows != 0 {
		t.Fatalf("read and missing writes created title state: rows=%d, err=%v", titleRows, err)
	}

	foreign := legacy
	foreign.Events = []string{"Событие второго владельца"}
	wantDiaryRecord(t, ctx, store, other, foreign, foreign, true)
	expectDayTitle(t, ctx, store, other, day,
		diary.DayTitle{Revision: 1, Title: new(foreign.Events[0]), Source: new(diary.DayTitleSourceAutomatic)})
	expectDayTitle(t, ctx, store, owner, day, diary.DayTitle{})

	const title = "  Название ☀️\r\n "
	expectAutomaticDayTitle(t, ctx, store, owner, day, 0, title, true)
	want := diary.DayTitle{Revision: 1, Title: new(title), Source: new(diary.DayTitleSourceAutomatic)}
	expectDayTitle(t, ctx, store, owner, day, want)

	added := diary.Entry{
		ID: "c2345678-1234-4abc-8def-1234567890ab", Date: day,
		Transcript: "Новая запись", Events: []string{"Событие", "Повтор"},
	}
	wantDiaryRecord(t, ctx, store, owner, added, added, true)
	wantDiaryRecord(t, ctx, store, owner, added, added, false)
	conflict := added
	conflict.Events = []string{"Повтор", "Событие"}
	if _, created, err := store.RecordEntry(ctx, owner, conflict); created || !errors.Is(err, diary.ErrEntryIDReused) {
		t.Fatalf("changed entry reused ID: created=%t, err=%v", created, err)
	}
	want.Revision = 2
	want.Title = new("Старое событие")
	expectDayTitle(t, ctx, store, owner, day, want)
	expectAutomaticDayTitle(t, ctx, store, owner, day, 1, "Запоздало после записи", false)

	const clarificationID = "d2345678-1234-4abc-8def-1234567890ab"
	for _, created := range []bool{true, false} {
		if got, err := store.RecordClarification(ctx, owner, day, legacy.ID, clarificationID, "Уточнение"); err != nil || got != created {
			t.Fatalf("record clarification: created=%t, err=%v, want created=%t", got, err, created)
		}
	}
	if created, err := store.RecordClarification(ctx, owner, day, legacy.ID, clarificationID, "Другое"); created ||
		!errors.Is(err, diary.ErrClarificationIDReused) {
		t.Fatalf("changed clarification reused ID: created=%t, err=%v", created, err)
	}
	expectAutomaticDayTitle(t, ctx, store, owner, day, 2, "Запоздало после уточнения", false)
	want.Revision = 3
	expectDayTitle(t, ctx, store, owner, day, want)
	expectDayTitle(t, ctx, store, owner, transcriptOnly.Date, diary.DayTitle{})

	pool.Close()
	reopened := diary.NewStore(openDiaryPool(t, ctx, config))
	if err := reopened.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	expectDayTitle(t, ctx, reopened, owner, day, want)
	wantDiaryRecord(t, ctx, reopened, owner, legacy, legacy, false)
	expectDayTitle(t, ctx, reopened, owner, day, want)
}

func TestDiaryDayTitleSerializesAutomaticWritesAndKeepsManualTitle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	_, pool := diaryDatabase(t, ctx)
	store := diary.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	first := diary.Entry{ID: id, Date: day, Events: []string{}}
	second := diary.Entry{ID: "b2345678-1234-4abc-8def-1234567890ab", Date: "2024-03-01", Events: []string{}}
	for _, fixture := range []diary.Entry{first, second} {
		wantDiaryRecord(t, ctx, store, owner, fixture, fixture, true)
	}
	start := make(chan struct{})
	type result struct {
		title   string
		applied bool
		err     error
	}
	results := make(chan result, 2)
	for _, title := range []string{"Первый расчёт", "Второй расчёт"} {
		go func() {
			<-start
			applied, err := store.ApplyAutomaticDayTitle(ctx, owner, first.Date, 0, title)
			results <- result{title, applied, err}
		}()
	}
	close(start)
	winner, stale := <-results, <-results
	if stale.applied {
		winner, stale = stale, winner
	}
	if winner.err != nil || stale.err != nil || !winner.applied || stale.applied {
		t.Fatalf("concurrent automatic writes: %+v, %+v", winner, stale)
	}
	expectDayTitle(t, ctx, store, owner, first.Date,
		diary.DayTitle{Revision: 1, Title: new(winner.title), Source: new(diary.DayTitleSourceAutomatic)})

	for _, scenario := range []struct {
		date     string
		revision int64
	}{{first.Date, 1}, {second.Date, 0}} {
		title := "  Мой заголовок\n "
		want := diary.DayTitle{Revision: scenario.revision + 1, Title: &title, Source: new(diary.DayTitleSourceManual)}
		if saved, err := store.SaveManualDayTitle(ctx, owner, scenario.date, title); err != nil || !reflect.DeepEqual(saved, want) {
			t.Fatalf("save manual title: %+v, %v", saved, err)
		}
		expectAutomaticDayTitle(t, ctx, store, owner, scenario.date, scenario.revision, "Старый расчёт", false)
		expectAutomaticDayTitle(t, ctx, store, owner, scenario.date, want.Revision, "Свежий расчёт", false)
		expectDayTitle(t, ctx, store, owner, scenario.date, want)
	}

	added := diary.Entry{ID: "c2345678-1234-4abc-8def-1234567890ab", Date: second.Date, Events: []string{"Новое событие"}}
	wantDiaryRecord(t, ctx, store, owner, added, added, true)
	title := "  Мой заголовок\n "
	expectAutomaticDayTitle(t, ctx, store, owner, second.Date, 2, "Расчёт с новым событием", false)
	expectDayTitle(t, ctx, store, owner, second.Date,
		diary.DayTitle{Revision: 2, Title: &title, Source: new(diary.DayTitleSourceManual)})
}

func TestDiaryDayTitleConcurrentManualAndEventWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	config, _ := diaryDatabase(t, ctx)
	config.ConnConfig.Tracer = dayTitleQueryTracer{}
	store := diary.NewStore(openDiaryPool(t, ctx, config))
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const automatic = "Автоматический заголовок"
	const initialRevision int64 = 1
	raceAutomatic := func(t *testing.T, date string, mutate func() error) bool {
		t.Helper()
		start := make(chan struct{})
		changed := make(chan error, 1)
		type result struct {
			applied bool
			err     error
		}
		calculated := make(chan result, 1)
		go func() {
			<-start
			applied, err := store.ApplyAutomaticDayTitle(ctx, owner, date, initialRevision, automatic)
			calculated <- result{applied, err}
		}()
		go func() {
			<-start
			changed <- mutate()
		}()
		close(start)
		actual, err := <-calculated, <-changed
		if actual.err != nil || err != nil {
			t.Fatalf("concurrent writes: automatic=%v, other=%v", actual.err, err)
		}
		return actual.applied
	}

	for _, order := range []struct {
		name, date, entryID string
		manualFirst         bool
	}{
		{"manual first", day, id, true},
		{"automatic first", "2024-03-02", "d2345678-1234-4abc-8def-1234567890ab", false},
	} {
		t.Run(order.name, func(t *testing.T) {
			entry := diary.Entry{ID: order.entryID, Date: order.date, Events: []string{"Исходное событие"}}
			wantDiaryRecord(t, ctx, store, owner, entry, entry, true)
			const manual = "Ручной заголовок"
			var saved diary.DayTitle
			var applied bool
			saveManual := func(ctx context.Context) error {
				var err error
				saved, err = store.SaveManualDayTitle(ctx, owner, entry.Date, manual)
				return err
			}
			saveAutomatic := func(ctx context.Context) error {
				var err error
				applied, err = store.ApplyAutomaticDayTitle(ctx, owner, entry.Date, initialRevision, automatic)
				return err
			}
			first, second := saveManual, saveAutomatic
			if !order.manualFirst {
				first, second = second, first
			}
			overlapDayTitleWrites(t, ctx, first, second)
			if applied == order.manualFirst {
				t.Fatalf("unexpected automatic outcome: applied=%t, manual first=%t", applied, order.manualFirst)
			}
			want := diary.DayTitle{Revision: initialRevision + 1, Title: new(manual), Source: new(diary.DayTitleSourceManual)}
			if applied {
				want.Revision++
			}
			if !reflect.DeepEqual(saved, want) {
				t.Fatalf("manual title: %+v, want %+v", saved, want)
			}
			expectDayTitle(t, ctx, store, owner, entry.Date, want)
			expectAutomaticDayTitle(t, ctx, store, owner, entry.Date, want.Revision, automatic, false)
		})
	}

	t.Run("confirmed event", func(t *testing.T) {
		entry := diary.Entry{ID: "b2345678-1234-4abc-8def-1234567890ab", Date: "2024-03-01", Events: []string{"Исходное событие"}}
		wantDiaryRecord(t, ctx, store, owner, entry, entry, true)
		const added = "Новое событие"
		var created bool
		applied := raceAutomatic(t, entry.Date, func() error {
			var err error
			created, err = store.RecordClarification(ctx, owner, entry.Date, entry.ID, "c2345678-1234-4abc-8def-1234567890ab", added)
			return err
		})
		entry.Events = append(entry.Events, added)
		actual, err := store.Entry(ctx, owner, entry.Date, entry.ID)
		if err != nil || !created || !reflect.DeepEqual(actual, entry) {
			t.Fatalf("confirmed event: created=%t, entry=%+v, err=%v, want %+v", created, actual, err, entry)
		}
		want := diary.DayTitle{
			Revision: initialRevision + 1,
			Title:    new("Исходное событие · Новое событие"),
			Source:   new(diary.DayTitleSourceAutomatic),
		}
		if applied {
			want.Revision++
		}
		expectDayTitle(t, ctx, store, owner, entry.Date, want)
		expectAutomaticDayTitle(t, ctx, store, owner, entry.Date, initialRevision, "Запоздалый расчёт", false)
		expectDayTitle(t, ctx, store, owner, entry.Date, want)
	})
}

type dayTitleTraceKey struct{}
type dayTitleQueryTracer struct{}

func (dayTitleQueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if hook, ok := ctx.Value(dayTitleTraceKey{}).(func(string)); ok {
		hook(data.SQL)
	}
	return ctx
}

func (dayTitleQueryTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func overlapDayTitleWrites(t *testing.T, ctx context.Context, first, second func(context.Context) error) {
	t.Helper()
	firstCommitting := make(chan struct{})
	secondStarted := make(chan struct{})
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	firstCtx := context.WithValue(ctx, dayTitleTraceKey{}, func(sql string) {
		if sql == "commit" {
			close(firstCommitting)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	})
	secondCtx := context.WithValue(ctx, dayTitleTraceKey{}, func(sql string) {
		if strings.Contains(sql, "WITH existing_day") || strings.Contains(sql, "RETURNING revision, source") {
			close(secondStarted)
		}
	})
	firstDone, secondDone := make(chan error, 1), make(chan error, 1)
	go func() { firstDone <- first(firstCtx) }()
	select {
	case <-firstCommitting:
	case err := <-firstDone:
		t.Fatalf("first title write did not reach commit: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	go func() { secondDone <- second(secondCtx) }()
	select {
	case <-secondStarted:
	case err := <-secondDone:
		t.Fatalf("second title write did not start: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(release)
	released = true
	if firstErr, secondErr := <-firstDone, <-secondDone; firstErr != nil || secondErr != nil {
		t.Fatalf("overlapping title writes: first=%v, second=%v", firstErr, secondErr)
	}
}

func TestDiaryDayTitleRejectsInvalidInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	_, pool := diaryDatabase(t, ctx)
	store := diary.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	entry := diary.Entry{ID: id, Date: day, Events: []string{}}
	wantDiaryRecord(t, ctx, store, owner, entry, entry, true)
	for _, title := range []string{"", "\u0085\t\n ", "a\x00b", "\xff"} {
		if _, err := store.SaveManualDayTitle(ctx, owner, day, title); !errors.Is(err, diary.ErrInvalidText) {
			t.Fatalf("invalid manual title: %v", err)
		}
		if applied, err := store.ApplyAutomaticDayTitle(ctx, owner, day, 0, title); applied || !errors.Is(err, diary.ErrInvalidText) {
			t.Fatalf("invalid automatic title: %t, %v", applied, err)
		}
	}
	if _, err := store.DayTitle(ctx, owner, "2023-02-29"); !errors.Is(err, diary.ErrInvalidDate) {
		t.Fatalf("invalid title date: %v", err)
	}
	if applied, err := store.ApplyAutomaticDayTitle(ctx, owner, day, -1, "Заголовок"); applied || !errors.Is(err, diary.ErrInvalidTitleRevision) {
		t.Fatalf("invalid title revision: %t, %v", applied, err)
	}
	expectDayTitle(t, ctx, store, owner, day, diary.DayTitle{})
}

func TestDiaryAutomaticTitleUsesOnlyConfirmedEventsFromItsDay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	_, pool := diaryDatabase(t, ctx)
	store := diary.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	entry := diary.Entry{ID: id, Date: day, Transcript: "Альбом куплен утром", Events: []string{"Дома", "Встреча с командой."}}
	foreign := diary.Entry{ID: id, Date: day, Events: []string{"Атлас другой учётной записи"}}
	neighbor := diary.Entry{ID: "b2345678-1234-4abc-8def-1234567890ab", Date: "2024-03-01", Events: []string{"Архив городской библиотеки"}}
	wantDiaryRecord(t, ctx, store, other, foreign, foreign, true)
	const clarificationID = "c2345678-1234-4abc-8def-1234567890ab"
	if created, err := store.RecordClarification(ctx, other, day, id, clarificationID, "Авиарейс в другом аккаунте"); err != nil || !created {
		t.Fatalf("record other account's clarification: created=%t, err=%v", created, err)
	}
	wantDiaryRecord(t, ctx, store, owner, neighbor, neighbor, true)
	wantDiaryRecord(t, ctx, store, owner, entry, entry, true)
	source := new(diary.DayTitleSourceAutomatic)
	expectDayTitle(t, ctx, store, owner, day, diary.DayTitle{Revision: 1, Title: new("Встреча с командой"), Source: source})

	for _, created := range []bool{true, false} {
		got, err := store.RecordClarification(ctx, owner, day, id, clarificationID, "Тренировка в парке")
		if err != nil || got != created {
			t.Fatalf("record clarification: created=%t, err=%v, want created=%t", got, err, created)
		}
	}
	wantDiaryRecord(t, ctx, store, owner, entry, entry, false)
	expectDayTitle(t, ctx, store, owner, day,
		diary.DayTitle{Revision: 2, Title: new("Встреча с командой · Тренировка в парке"), Source: source})
	expectDayTitle(t, ctx, store, other, day, diary.DayTitle{
		Revision: 2, Title: new("Авиарейс в другом аккаунте · Атлас другой учётной записи"), Source: source,
	})
	expectDayTitle(t, ctx, store, owner, neighbor.Date, diary.DayTitle{Revision: 1, Title: new(neighbor.Events[0]), Source: source})
}

func TestDiaryAutomaticTitleReadsWholeDayAndSkipsEmptyCandidates(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	_, pool := diaryDatabase(t, ctx)
	store := diary.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 20; i++ {
		entry := diary.Entry{
			ID: fmt.Sprintf("%08x-1234-4abc-8def-1234567890ab", i), Date: day,
			Transcript: "Только расшифровка", Events: []string{},
		}
		wantDiaryRecord(t, ctx, store, owner, entry, entry, true)
	}
	expectDayTitle(t, ctx, store, owner, day, diary.DayTitle{})
	last := diary.Entry{ID: "a2345678-1234-4abc-8def-1234567890ab", Date: day, Events: []string{"Забрал книги в библиотеке"}}
	wantDiaryRecord(t, ctx, store, owner, last, last, true)
	source := new(diary.DayTitleSourceAutomatic)
	expectDayTitle(t, ctx, store, owner, day, diary.DayTitle{Revision: 1, Title: new(last.Events[0]), Source: source})

	empty := diary.Entry{
		ID: "b2345678-1234-4abc-8def-1234567890ab", Date: "2024-03-01",
		Transcript: "Подробное описание в расшифровке", Events: []string{"", "…", "123", "☀️"},
	}
	wantDiaryRecord(t, ctx, store, owner, empty, empty, true)
	expectDayTitle(t, ctx, store, owner, empty.Date, diary.DayTitle{Revision: 1})
	const previous = "Автоматический заголовок из предыдущего расчёта"
	expectAutomaticDayTitle(t, ctx, store, owner, empty.Date, 1, previous, true)
	empty.ID = "c2345678-1234-4abc-8def-1234567890ab"
	wantDiaryRecord(t, ctx, store, owner, empty, empty, true)
	expectDayTitle(t, ctx, store, owner, empty.Date, diary.DayTitle{Revision: 3, Title: new(previous), Source: source})
}

func TestDiaryAutomaticTitleCombinesOverlappingWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	config, _ := diaryDatabase(t, ctx)
	config.ConnConfig.Tracer = dayTitleQueryTracer{}
	store := diary.NewStore(openDiaryPool(t, ctx, config))
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	write := func(entryID, event string) func(context.Context) error {
		return func(ctx context.Context) error {
			_, created, err := store.RecordEntry(ctx, owner, diary.Entry{ID: entryID, Date: day, Events: []string{event}})
			if err == nil && !created {
				return errors.New("expected a new diary entry")
			}
			return err
		}
	}
	overlapDayTitleWrites(t, ctx, write(id, "Тренировка в парке"),
		write("b2345678-1234-4abc-8def-1234567890ab", "Встреча с командой"))
	expectDayTitle(t, ctx, store, owner, day, diary.DayTitle{
		Revision: 2, Title: new("Встреча с командой · Тренировка в парке"), Source: new(diary.DayTitleSourceAutomatic),
	})
}

func expectDayTitle(t *testing.T, ctx context.Context, store *diary.Store, account, date string, want diary.DayTitle) {
	t.Helper()
	state, err := store.DayTitle(ctx, account, date)
	if err != nil || !reflect.DeepEqual(state, want) {
		t.Fatalf("read title for %s: %+v, %v, want %+v", date, state, err, want)
	}
}

func expectAutomaticDayTitle(t *testing.T, ctx context.Context, store *diary.Store, account, date string, revision int64, title string, want bool) {
	t.Helper()
	applied, err := store.ApplyAutomaticDayTitle(ctx, account, date, revision, title)
	if err != nil || applied != want {
		t.Fatalf("apply automatic title at %s rev %d: %t, %v, want %t", date, revision, applied, err, want)
	}
}
