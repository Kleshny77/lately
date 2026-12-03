package healthweight_test

import (
	"context"
	"crypto/rand"
	"errors"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"lately/internal/healthweight"
	"lately/internal/nutrition"
)

const (
	owner       = "synthetic-weight-owner"
	other       = "synthetic-weight-other"
	source      = "ab000000-0000-4000-8000-000000000001"
	otherSource = "ab000000-0000-4000-8000-000000000002"
	firstID     = "dc000000-0000-4000-8000-000000000001"
	secondID    = "dc000000-0000-4000-8000-000000000002"
	thirdID     = "dc000000-0000-4000-8000-000000000003"
)

func TestWeightSyncReplayAndAccountIsolation(t *testing.T) {
	store, ctx := weightStore(t)
	earlier := measurement(firstID, 1, 70.125)
	later := measurement(secondID, 3, 70.25)
	initial := readWeight(t, ctx, store, owner)
	if initial.Sync != (healthweight.SyncState{}) || initial.Latest != nil ||
		initial.Measurements == nil || len(initial.Measurements) != 0 || initial.HasMore {
		t.Fatalf("unexpected default state: %+v", initial)
	}

	packet := healthweight.Batch{SourceID: source, Upserts: []healthweight.Measurement{earlier, later}}
	if _, err := store.Apply(ctx, owner, packet); !errors.Is(err, healthweight.ErrSyncDisabled) {
		t.Fatalf("write without consent: %v", err)
	}
	optIn := healthweight.SetSyncInput{Enabled: true, SourceID: strings.ToUpper(source)}
	enabled := setSync(t, ctx, store, owner, optIn)
	if !enabled.Enabled || enabled.SourceID == nil || *enabled.SourceID != source || enabled.Revision != 1 || enabled.LastSyncedAt != nil {
		t.Fatalf("unexpected opt-in: %+v", enabled)
	}
	if retry := setSync(t, ctx, store, owner, optIn); !reflect.DeepEqual(retry, enabled) {
		t.Fatalf("opt-in retry changed state: %+v", retry)
	}

	packet.BaseRevision = enabled.Revision
	saved := applyBatch(t, ctx, store, owner, packet)
	if saved.Revision != 2 || saved.LastSyncedAt == nil {
		t.Fatalf("unexpected saved state: %+v", saved)
	}
	if again := applyBatch(t, ctx, store, owner, packet); !reflect.DeepEqual(again, saved) {
		t.Fatalf("retry changed state: %+v", again)
	}
	changed := packet
	changed.Upserts = []healthweight.Measurement{earlier}
	if _, err := store.Apply(ctx, owner, changed); !errors.Is(err, healthweight.ErrRevisionConflict) {
		t.Fatalf("different payload with the same base: %v", err)
	}
	changed.BaseRevision = saved.Revision
	changed.SourceID = otherSource
	if _, err := store.Apply(ctx, owner, changed); !errors.Is(err, healthweight.ErrSourceConflict) {
		t.Fatalf("different source: %v", err)
	}
	if _, err := store.SetSync(ctx, owner, healthweight.SetSyncInput{
		Enabled: true, SourceID: otherSource, BaseRevision: saved.Revision,
	}); !errors.Is(err, healthweight.ErrSourceConflict) {
		t.Fatalf("different source attempted to take over: %v", err)
	}
	ownerSnapshot := readWeight(t, ctx, store, owner)
	if !reflect.DeepEqual(ownerSnapshot.Sync, saved) || ownerSnapshot.Latest == nil ||
		!equalMeasurements(*ownerSnapshot.Latest, later) ||
		len(ownerSnapshot.Measurements) != 2 ||
		!equalMeasurements(ownerSnapshot.Measurements[0], later) ||
		!equalMeasurements(ownerSnapshot.Measurements[1], earlier) {
		t.Fatalf("unexpected owner snapshot: %+v", ownerSnapshot)
	}
	otherSnapshot := readWeight(t, ctx, store, other)
	if otherSnapshot.Latest != nil || len(otherSnapshot.Measurements) != 0 {
		t.Fatalf("other account sees owner's values: %+v", otherSnapshot)
	}
	otherEnabled := setSync(t, ctx, store, other, healthweight.SetSyncInput{Enabled: true, SourceID: otherSource})
	otherMeasurement := measurement(later.ID, 4, 90)
	applyBatch(t, ctx, store, other, healthweight.Batch{
		SourceID: otherSource, BaseRevision: otherEnabled.Revision, Upserts: []healthweight.Measurement{otherMeasurement},
	})
	if got := readWeight(t, ctx, store, other); got.Latest == nil || !equalMeasurements(*got.Latest, otherMeasurement) {
		t.Fatalf("other account's UUID collided: %+v", got)
	}
	if got := readWeight(t, ctx, store, owner); !reflect.DeepEqual(got, ownerSnapshot) {
		t.Fatalf("owner snapshot changed through a different account: %+v", got)
	}
}

func TestExplicitDisableFencesPendingInitialEnable(t *testing.T) {
	store, ctx := weightStore(t)
	pending := healthweight.SetSyncInput{Enabled: true, SourceID: source, BaseRevision: 0}
	stop := healthweight.SetSyncInput{BaseRevision: 0}
	stopped := setSync(t, ctx, store, owner, stop)
	if stopped.Enabled || stopped.Revision != 1 || stopped.SourceID != nil {
		t.Fatalf("explicit initial opt-out did not advance revision: %+v", stopped)
	}
	if replay := setSync(t, ctx, store, owner, stop); !reflect.DeepEqual(replay, stopped) {
		t.Fatalf("exact opt-out retry advanced revision: %+v", replay)
	}
	if _, err := store.SetSync(ctx, owner, pending); !errors.Is(err, healthweight.ErrRevisionConflict) {
		t.Fatalf("pending initial opt-in survived explicit opt-out: %v", err)
	}
	pending.BaseRevision = stopped.Revision
	if resumed := setSync(t, ctx, store, owner, pending); !resumed.Enabled || resumed.Revision != 2 {
		t.Fatalf("fresh opt-in failed: %+v", resumed)
	}
}

func TestWeightDeleteAndDisableFenceReplays(t *testing.T) {
	store, ctx := weightStore(t)
	row := measurement(firstID, 1, 70)
	enabled := setSync(t, ctx, store, owner, healthweight.SetSyncInput{Enabled: true, SourceID: source})
	first := healthweight.Batch{SourceID: source, BaseRevision: enabled.Revision, Upserts: []healthweight.Measurement{row}}
	added := applyBatch(t, ctx, store, owner, first)
	removed := applyBatch(t, ctx, store, owner, healthweight.Batch{
		SourceID: source, BaseRevision: added.Revision, Deletes: []string{firstID},
	})

	if _, err := store.Apply(ctx, owner, first); !errors.Is(err, healthweight.ErrRevisionConflict) {
		t.Fatalf("stale upload could revive an older value: %v", err)
	}
	rebased := healthweight.Batch{
		SourceID: source, BaseRevision: removed.Revision,
		Upserts: []healthweight.Measurement{measurement(secondID, 2, 71), row},
	}
	if _, err := store.Apply(ctx, owner, rebased); !errors.Is(err, healthweight.ErrDeletedMeasurement) {
		t.Fatalf("retired UUID in a newer upload: %v", err)
	}
	if got := readWeight(t, ctx, store, owner); got.Latest != nil || len(got.Measurements) != 0 ||
		!reflect.DeepEqual(got.Sync, removed) {
		t.Fatalf("rejected batch partly applied: %+v", got)
	}

	current := applyBatch(t, ctx, store, owner, healthweight.Batch{
		SourceID: source, BaseRevision: removed.Revision,
		Upserts: []healthweight.Measurement{measurement(secondID, 2, 71)},
	})
	waiting := healthweight.Batch{
		SourceID: source, BaseRevision: current.Revision,
		Upserts: []healthweight.Measurement{measurement(thirdID, 3, 72)},
	}
	stop := healthweight.SetSyncInput{BaseRevision: current.Revision}
	disabled := setSync(t, ctx, store, owner, stop)
	if disabled.Enabled || disabled.Revision != current.Revision+1 ||
		!reflect.DeepEqual(disabled.LastSyncedAt, current.LastSyncedAt) {
		t.Fatalf("unexpected disable state: %+v", disabled)
	}
	if retry := setSync(t, ctx, store, owner, stop); !reflect.DeepEqual(retry, disabled) {
		t.Fatalf("retry changed disabled state: %+v", retry)
	}
	if _, err := store.Apply(ctx, owner, waiting); !errors.Is(err, healthweight.ErrSyncDisabled) {
		t.Fatalf("request arrived after opt-out: %v", err)
	}
	if got := readWeight(t, ctx, store, owner); got.Latest == nil || got.Latest.ID != secondID || len(got.Measurements) != 1 {
		t.Fatalf("opt-out should preserve reading: %+v", got)
	}
	resumed := setSync(t, ctx, store, owner, healthweight.SetSyncInput{
		Enabled: true, SourceID: source, BaseRevision: disabled.Revision,
	})
	if resumed.Revision != disabled.Revision+1 {
		t.Fatalf("opt-in reused an old version: %+v", resumed)
	}
	if _, err := store.Apply(ctx, owner, waiting); !errors.Is(err, healthweight.ErrRevisionConflict) {
		t.Fatalf("request started before opt-out survived re-enable: %v", err)
	}
	if _, err := store.SetSync(ctx, owner, stop); !errors.Is(err, healthweight.ErrRevisionConflict) {
		t.Fatalf("stale disable succeeded after re-enable: %v", err)
	}
}

func TestWeightWriteSerializesConcurrentBatches(t *testing.T) {
	store, ctx := weightStore(t)
	enabled := setSync(t, ctx, store, owner, healthweight.SetSyncInput{Enabled: true, SourceID: source})
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, id := range []string{firstID, secondID} {
		go func() {
			<-start
			_, err := store.Apply(ctx, owner, healthweight.Batch{
				SourceID: source, BaseRevision: enabled.Revision,
				Upserts: []healthweight.Measurement{measurement(id, 1, 70)},
			})
			errs <- err
		}()
	}
	close(start)
	a, b := <-errs, <-errs
	if a == nil {
		a, b = b, a
	}
	if !errors.Is(a, healthweight.ErrRevisionConflict) || b != nil {
		t.Fatalf("expected one winner and one conflict, got %v and %v", a, b)
	}
	snapshot := readWeight(t, ctx, store, owner)
	if snapshot.Sync.Revision != enabled.Revision+1 || len(snapshot.Measurements) != 1 {
		t.Fatalf("concurrent batch partly applied: %+v", snapshot)
	}
}

func TestWeightHistoryBoundsAndStableOrdering(t *testing.T) {
	store, ctx := weightStore(t)
	first := measurement(firstID, 1, 70)
	second := measurement(secondID, 1, 71)
	latest := measurement(thirdID, 2, 72)
	state := setSync(t, ctx, store, owner, healthweight.SetSyncInput{Enabled: true, SourceID: source})
	applyBatch(t, ctx, store, owner, healthweight.Batch{
		SourceID: source, BaseRevision: state.Revision, Upserts: []healthweight.Measurement{second, latest, first},
	})
	for _, limit := range []int{1, 2} {
		snapshot, err := store.Read(ctx, owner, &first.MeasuredAt, &latest.MeasuredAt, limit)
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.Latest == nil || !equalMeasurements(*snapshot.Latest, latest) ||
			len(snapshot.Measurements) != limit || !equalMeasurements(snapshot.Measurements[0], first) ||
			snapshot.HasMore != (limit == 1) ||
			(limit == 2 && !equalMeasurements(snapshot.Measurements[1], second)) {
			t.Fatalf("unexpected limited history (limit %d): %+v", limit, snapshot)
		}
	}
}

func TestWeightReadHidesFutureMeasurements(t *testing.T) {
	store, ctx := weightStore(t)
	past := measurement(firstID, 1, 70)
	future := healthweight.Measurement{
		ID: secondID, MeasuredAt: time.Now().Add(24 * time.Hour), Kilograms: 71,
	}
	state := setSync(t, ctx, store, owner, healthweight.SetSyncInput{Enabled: true, SourceID: source})
	applyBatch(t, ctx, store, owner, healthweight.Batch{
		SourceID: source, BaseRevision: state.Revision, Upserts: []healthweight.Measurement{past, future},
	})
	result := readWeight(t, ctx, store, owner)
	if result.Latest == nil || !equalMeasurements(*result.Latest, past) ||
		len(result.Measurements) != 1 || !equalMeasurements(result.Measurements[0], past) {
		t.Fatalf("future measurement surfaced in history or latest: %+v", result)
	}
}

func TestInvalidWeightBatchDoesNotUpdateState(t *testing.T) {
	store, ctx := weightStore(t)
	state := setSync(t, ctx, store, owner, healthweight.SetSyncInput{Enabled: true, SourceID: source})
	valid := measurement(firstID, 1, 70)
	for _, test := range []struct {
		name    string
		upserts []healthweight.Measurement
		deletes []string
	}{
		{name: "unknown deletion ID", upserts: []healthweight.Measurement{valid}, deletes: []string{""}},
		{name: "duplicate upsert", upserts: []healthweight.Measurement{valid, measurement(strings.ToUpper(firstID), 2, 72)}},
		{name: "duplicate removal", deletes: []string{firstID, strings.ToUpper(firstID)}},
		{name: "overlap", upserts: []healthweight.Measurement{valid}, deletes: []string{strings.ToUpper(firstID)}},
		{name: "infinite", upserts: []healthweight.Measurement{valid, measurement(secondID, 2, math.Inf(1))}},
		{name: "not a number", upserts: []healthweight.Measurement{valid, measurement(secondID, 2, math.NaN())}},
		{name: "zero", upserts: []healthweight.Measurement{valid, measurement(secondID, 2, 0)}},
		{name: "negative", upserts: []healthweight.Measurement{valid, measurement(secondID, 2, -70)}},
		{name: "missing date", upserts: []healthweight.Measurement{valid, {ID: secondID, Kilograms: 70}}},
		{name: "too many changes", deletes: make([]string, healthweight.MaxBatchChanges+1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := store.Apply(ctx, owner, healthweight.Batch{
				SourceID: source, BaseRevision: state.Revision, Upserts: test.upserts, Deletes: test.deletes,
			})
			if !errors.Is(err, healthweight.ErrInvalidInput) {
				t.Fatalf("invalid input accepted: %v", err)
			}
			if got := readWeight(t, ctx, store, owner); !reflect.DeepEqual(got.Sync, state) || got.Latest != nil {
				t.Fatalf("invalid write changed state: %+v", got)
			}
		})
	}
}

func measurement(id string, day int, kilograms float64) healthweight.Measurement {
	return healthweight.Measurement{
		ID: id, MeasuredAt: time.Date(2020, 12, day, 0, 0, 0, 0, time.UTC), Kilograms: kilograms,
	}
}

func equalMeasurements(left, right healthweight.Measurement) bool {
	return left.ID == right.ID && left.MeasuredAt.Equal(right.MeasuredAt) && left.Kilograms == right.Kilograms
}

func setSync(t *testing.T, ctx context.Context, store *healthweight.Store, account string, settings healthweight.SetSyncInput) healthweight.SyncState {
	t.Helper()
	state, err := store.SetSync(ctx, account, settings)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func applyBatch(t *testing.T, ctx context.Context, store *healthweight.Store, account string, batch healthweight.Batch) healthweight.SyncState {
	t.Helper()
	state, err := store.Apply(ctx, account, batch)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func readWeight(t *testing.T, ctx context.Context, store *healthweight.Store, account string) healthweight.Snapshot {
	t.Helper()
	snapshot, err := store.Read(ctx, account, nil, nil, healthweight.MaxHistoryLimit)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func weightStore(t *testing.T) (*healthweight.Store, context.Context) {
	t.Helper()
	dsn := os.Getenv("DAILY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("DAILY_TEST_DATABASE_URL is required for weight sync integration")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgxpool.NewWithConfig(ctx, config.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := "healthweight_test_" + strings.ToLower(rand.Text())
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
	config.MaxConns = max(config.MaxConns, 3)
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	accounts := nutrition.NewStore(pool)
	if err := accounts.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{owner, other} {
		if err := accounts.EnsureAccount(ctx, account); err != nil {
			t.Fatal(err)
		}
	}
	store := healthweight.NewStore(pool)
	for range 2 {
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	return store, ctx
}
