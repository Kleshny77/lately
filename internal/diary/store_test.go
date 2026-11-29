package diary_test

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"lately/internal/diary"
	"lately/internal/nutrition"
)

const (
	owner = "synthetic-diary-owner"
	other = "synthetic-other-account"
	id    = "a2345678-1234-4abc-8def-1234567890ab"
	day   = "2024-02-29"
)

func TestDiaryEntryKeepsExactTextAndOwnershipAfterReopen(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	config, pool := diaryDatabase(t, ctx)
	store := diary.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	input := diary.Entry{
		ID: id, Date: day, Transcript: " \nУтром гулял ☀️.\r\n  Вечером читал.  ",
		Events: []string{"  Гулял, утром.  ", "Читал\n«Книгу».", "  Гулял, утром.  "},
	}
	wantDiaryRecord(t, ctx, store, owner, input, input, true)

	transcriptOnly := diary.Entry{ID: "b2345678-1234-4abc-8def-1234567890ab", Date: day, Transcript: "\ufeff  Отдельная запись\n"}
	wantTranscriptOnly := transcriptOnly
	wantTranscriptOnly.Events = []string{}
	wantDiaryRecord(t, ctx, store, owner, transcriptOnly, wantTranscriptOnly, true)
	foreign := diary.Entry{ID: id, Date: "2024-03-01", Transcript: "Чужой тестовый текст", Events: []string{"Чужое событие"}}
	wantDiaryRecord(t, ctx, store, other, foreign, foreign, true)

	pool.Close()
	store = diary.NewStore(openDiaryPool(t, ctx, config))
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		account string
		want    diary.Entry
	}{{owner, input}, {owner, wantTranscriptOnly}, {other, foreign}} {
		got, err := store.Entry(ctx, test.account, test.want.Date, test.want.ID)
		if err != nil || !reflect.DeepEqual(got, test.want) {
			t.Fatalf("read own entry: got %+v, err=%v, want %+v", got, err, test.want)
		}
	}
	uppercase := input
	uppercase.ID = strings.ToUpper(input.ID)
	wantDiaryRecord(t, ctx, store, owner, uppercase, input, false)
	wantDiaryRecord(t, ctx, store, owner, wantTranscriptOnly, wantTranscriptOnly, false)

	changed := []diary.Entry{input, input, input, input}
	changed[0].Date = foreign.Date
	changed[1].Transcript = strings.TrimSpace(input.Transcript)
	changed[2].Events = []string{input.Events[1], input.Events[0], input.Events[2]}
	changed[3].Events = []string{input.Events[0], input.Events[1]}
	for _, command := range changed {
		if got, created, err := store.RecordEntry(ctx, owner, command); created || !errors.Is(err, diary.ErrEntryIDReused) {
			t.Fatalf("changed command returned %+v, created=%t, err=%v", got, created, err)
		}
	}
	for _, test := range []struct{ account, date, id string }{
		{owner, foreign.Date, id},
		{other, day, id},
		{other, day, transcriptOnly.ID},
	} {
		if got, err := store.Entry(ctx, test.account, test.date, test.id); !errors.Is(err, diary.ErrNotFound) {
			t.Fatalf("read inaccessible entry: %+v, err=%v", got, err)
		}
	}
	wantDiaryRecord(t, ctx, store, owner, input, input, false)
}

func TestDiaryConcurrentMigrationAndRecords(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	_, pool := diaryDatabase(t, ctx)
	store := diary.NewStore(pool)
	migrations := make(chan error, 3)
	for range cap(migrations) {
		go func() { migrations <- store.Migrate(ctx) }()
	}
	for range cap(migrations) {
		if err := <-migrations; err != nil {
			t.Fatal(err)
		}
	}

	inputs := []diary.Entry{
		{ID: id, Date: day, Transcript: "  Первый текст ", Events: []string{"Первое событие"}},
		{ID: id, Date: day, Transcript: "  Другой текст ", Events: []string{"Другое событие"}},
	}
	type result struct {
		input, saved diary.Entry
		created      bool
		err          error
	}
	const attempts = 8
	start := make(chan struct{})
	results := make(chan result, attempts)
	for i := range attempts {
		input := inputs[i%len(inputs)]
		go func() {
			<-start
			saved, created, err := store.RecordEntry(ctx, owner, input)
			results <- result{input: input, saved: saved, created: created, err: err}
		}()
	}
	close(start)
	var created, conflicts int
	for range attempts {
		receipt := <-results
		if errors.Is(receipt.err, diary.ErrEntryIDReused) && !receipt.created && receipt.saved.ID == "" {
			conflicts++
			continue
		}
		if receipt.err != nil || !reflect.DeepEqual(receipt.saved, receipt.input) {
			t.Fatalf("concurrent record returned %+v, want %+v: %v", receipt.saved, receipt.input, receipt.err)
		}
		if receipt.created {
			created++
		}
	}
	if created != 1 || conflicts != attempts/2 {
		t.Fatalf("concurrent marks created %d entries with %d conflicts", created, conflicts)
	}
}

func TestDiaryRejectsInvalidKeysAndText(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	_, pool := diaryDatabase(t, ctx)
	store := diary.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		entry diary.Entry
		want  error
	}{
		{diary.Entry{ID: "not-a-uuid", Date: day}, diary.ErrInvalidID},
		{diary.Entry{ID: strings.ReplaceAll(id, "-", ""), Date: day}, diary.ErrInvalidID},
		{diary.Entry{ID: id, Date: "2024-2-29"}, diary.ErrInvalidDate},
		{diary.Entry{ID: id, Date: "2023-02-29"}, diary.ErrInvalidDate},
		{diary.Entry{ID: id, Date: "0000-01-01"}, diary.ErrInvalidDate},
		{diary.Entry{ID: id, Date: day, Transcript: "text\x00tail"}, diary.ErrInvalidText},
		{diary.Entry{ID: id, Date: day, Transcript: "\xff"}, diary.ErrInvalidText},
		{diary.Entry{ID: id, Date: day, Events: []string{"valid event", "\x00"}}, diary.ErrInvalidText},
		{diary.Entry{ID: id, Date: day, Events: []string{"valid event", "\xff"}}, diary.ErrInvalidText},
	} {
		if _, created, err := store.RecordEntry(ctx, owner, test.entry); created || !errors.Is(err, test.want) {
			t.Fatalf("invalid write: created=%t, err=%v, want %v", created, err, test.want)
		}
	}
	if _, err := store.Entry(ctx, owner, day, id); !errors.Is(err, diary.ErrNotFound) {
		t.Fatalf("invalid writes left an entry: %v", err)
	}
	if _, err := store.Entry(ctx, owner, day, "invalid"); !errors.Is(err, diary.ErrInvalidID) {
		t.Fatalf("invalid read ID: %v", err)
	}
	if _, err := store.Entry(ctx, owner, "2024-02-30", id); !errors.Is(err, diary.ErrInvalidDate) {
		t.Fatalf("invalid read date: %v", err)
	}
}

func wantDiaryRecord(t *testing.T, ctx context.Context, store *diary.Store, account string, input, want diary.Entry, wantCreated bool) {
	t.Helper()
	got, created, err := store.RecordEntry(ctx, account, input)
	if err != nil || created != wantCreated || !reflect.DeepEqual(got, want) {
		t.Fatalf("recorded %+v, created=%t, err=%v, want %+v and created=%t", got, created, err, want, wantCreated)
	}
}

func diaryDatabase(t *testing.T, ctx context.Context) (*pgxpool.Config, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("DAILY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("DAILY_TEST_DATABASE_URL is required for PostgreSQL integration")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin := openDiaryPool(t, ctx, config)
	schema := "diary_test_" + strings.ToLower(rand.Text())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.Exec(cleanup, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	config.ConnConfig.RuntimeParams["search_path"] = schema
	config.ConnConfig.RuntimeParams["timezone"] = "America/New_York"
	config.MaxConns = max(config.MaxConns, 3)
	pool := openDiaryPool(t, ctx, config)
	store := nutrition.NewStore(pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{owner, other} {
		if err := store.EnsureAccount(ctx, account); err != nil {
			t.Fatal(err)
		}
	}
	return config, pool
}

func openDiaryPool(t *testing.T, ctx context.Context, config *pgxpool.Config) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.NewWithConfig(ctx, config.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
