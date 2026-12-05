package healthimport

import (
	"reflect"
	"slices"
	"testing"
	"time"
)

type sourceScope struct {
	account  string
	platform string
	source   string
	metric   string
}

type objectKey struct {
	scope sourceScope
	id    string
}

type reading struct {
	verifiedOrigin string
	start          time.Time
	end            time.Time
	quantity       int
}

type upsert struct {
	key      objectKey
	revision int
	reading  reading
}

type partialWindow struct {
	scope sourceScope
	start time.Time
	end   time.Time
}

type batch struct {
	upserts []upsert
	deletes []objectKey
	partial *partialWindow
}

type objectState struct {
	revision   int
	candidates map[reading]bool
}

type snapshot struct {
	observations   map[objectKey]objectState
	deleted        map[objectKey]bool
	partialWindows map[partialWindow]bool
	manualBoundary time.Time
}

// This rehearsal receives normalized observations. Delivery time is diagnostic.
type replay struct {
	state          snapshot
	lastReceivedAt time.Time
}

func (r *replay) apply(incoming batch, receivedAt time.Time) {
	r.lastReceivedAt = receivedAt
	if incoming.partial != nil {
		r.state.partialWindows[*incoming.partial] = true
	}
	for _, key := range incoming.deletes {
		delete(r.state.observations, key)
		r.state.deleted[key] = true
	}
	for _, observation := range incoming.upserts {
		if r.state.deleted[observation.key] {
			continue
		}
		current, exists := r.state.observations[observation.key]
		if !exists || observation.revision > current.revision {
			current = objectState{revision: observation.revision, candidates: make(map[reading]bool)}
		}
		if observation.revision == current.revision {
			current.candidates[observation.reading] = true
			r.state.observations[observation.key] = current
		}
	}
}

func TestHealthReplayScopesDeletesAndKeepsRevisionConflicts(t *testing.T) {
	past := time.Date(2026, 12, 4, 7, 0, 0, 0, time.UTC)
	apple := sourceScope{account: "owner", platform: "healthkit", source: "feed", metric: "sleep"}
	oldKey := objectKey{scope: apple, id: "original-uuid"}
	newKey := objectKey{scope: apple, id: "replacement-uuid"}
	oldNight := reading{verifiedOrigin: "night-1", start: past.Add(-7 * time.Hour), end: past}
	newNight := reading{verifiedOrigin: "night-1", start: past.Add(-7 * time.Hour), end: past.Add(10 * time.Minute)}

	android := apple
	android.platform = "health-connect"
	reconnected := apple
	reconnected.source = "different-feed"
	otherOwner := apple
	otherOwner.account = "different-owner"
	weight := apple
	weight.metric = "weight"

	androidKey := objectKey{scope: android, id: oldKey.id}
	otherFeedKey := objectKey{scope: reconnected, id: oldKey.id}
	otherOwnerKey := objectKey{scope: otherOwner, id: oldKey.id}
	weightKey := objectKey{scope: weight, id: oldKey.id}
	androidNight := reading{start: past.Add(-7 * time.Hour), end: past.Add(40 * time.Minute)}
	otherNight := reading{start: past.Add(-7 * time.Hour), end: past.Add(20 * time.Minute)}
	originalWeight := reading{start: past, quantity: 74_400}
	revisedWeight := reading{start: past.Add(30 * time.Minute), quantity: 74_800}
	conflictingWeight := reading{start: revisedWeight.start, quantity: 74_900}

	a := batch{upserts: []upsert{
		{key: oldKey, revision: 1, reading: oldNight},
		{key: weightKey, revision: 1, reading: originalWeight},
		{key: weightKey, revision: 2, reading: revisedWeight},
		{key: androidKey, revision: 1, reading: androidNight},
		{key: otherFeedKey, revision: 1, reading: otherNight},
		{key: otherOwnerKey, revision: 1, reading: otherNight},
	}}
	b := batch{upserts: []upsert{
		{key: newKey, revision: 2, reading: newNight},
		{key: weightKey, revision: 2, reading: conflictingWeight},
	}}
	deletion := batch{deletes: []objectKey{oldKey}}
	want := snapshot{
		observations: map[objectKey]objectState{
			newKey:        {revision: 2, candidates: map[reading]bool{newNight: true}},
			androidKey:    {revision: 1, candidates: map[reading]bool{androidNight: true}},
			otherFeedKey:  {revision: 1, candidates: map[reading]bool{otherNight: true}},
			otherOwnerKey: {revision: 1, candidates: map[reading]bool{otherNight: true}},
			weightKey:     {revision: 2, candidates: map[reading]bool{revisedWeight: true, conflictingWeight: true}},
		},
		deleted:        map[objectKey]bool{oldKey: true},
		partialWindows: map[partialWindow]bool{},
	}
	checkDeliveryOrders(t, time.Time{}, want, a, b, deletion)
}

func TestPartialHealthReplayPreservesManualBoundary(t *testing.T) {
	date := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	apple := sourceScope{account: "owner", platform: "healthkit", source: "feed", metric: "sleep"}
	android := sourceScope{account: "owner", platform: "health-connect", source: "feed", metric: "sleep"}
	appleKey := objectKey{scope: apple, id: "night"}
	androidKey := objectKey{scope: android, id: "night"}
	earlierKey := objectKey{scope: android, id: "earlier"}
	omittedKey := objectKey{scope: android, id: "omitted"}
	appleNight := reading{start: date, end: date.Add(7*time.Hour + 10*time.Minute)}
	originalAndroidNight := reading{start: date, end: date.Add(7*time.Hour + 45*time.Minute)}
	androidNight := reading{start: date, end: date.Add(7*time.Hour + 55*time.Minute)}
	earlierNight := reading{
		start: date.Add(-24 * time.Hour),
		end:   date.Add(-17 * time.Hour),
	}
	omittedNap := reading{start: date.Add(9 * time.Hour), end: date.Add(10 * time.Hour)}
	confirmed := date.Add(7*time.Hour + 20*time.Minute)
	window := partialWindow{scope: android, start: date, end: date.Add(12 * time.Hour)}
	a := batch{upserts: []upsert{
		{key: appleKey, revision: 1, reading: appleNight},
		{key: androidKey, revision: 1, reading: originalAndroidNight},
		{key: earlierKey, revision: 1, reading: earlierNight},
		{key: omittedKey, revision: 1, reading: omittedNap},
	}}
	b := batch{
		upserts: []upsert{{key: androidKey, revision: 2, reading: androidNight}},
		partial: &window,
	}
	want := snapshot{
		observations: map[objectKey]objectState{
			appleKey:   {revision: 1, candidates: map[reading]bool{appleNight: true}},
			androidKey: {revision: 2, candidates: map[reading]bool{androidNight: true}},
			earlierKey: {revision: 1, candidates: map[reading]bool{earlierNight: true}},
			omittedKey: {revision: 1, candidates: map[reading]bool{omittedNap: true}},
		},
		deleted:        map[objectKey]bool{},
		partialWindows: map[partialWindow]bool{window: true},
		manualBoundary: date.Add(7*time.Hour + 20*time.Minute),
	}
	checkDeliveryOrders(t, confirmed, want, a, b)
}

func checkDeliveryOrders(t *testing.T, confirmed time.Time, want snapshot, packets ...batch) {
	t.Helper()
	deliveredAt := time.Date(2026, 12, 5, 23, 0, 0, 0, time.UTC)
	reversed := slices.Clone(packets)
	slices.Reverse(reversed)
	orders := []struct {
		name    string
		batches []batch
	}{
		{name: "forward", batches: packets},
		{name: "reverse", batches: reversed},
		{name: "forward with retries", batches: slices.Concat(packets, packets)},
		{name: "reverse with retries", batches: slices.Concat(reversed, reversed)},
	}
	for _, order := range orders {
		t.Run(order.name, func(t *testing.T) {
			rehearsal := replay{state: snapshot{
				observations:   make(map[objectKey]objectState),
				deleted:        make(map[objectKey]bool),
				partialWindows: make(map[partialWindow]bool),
				manualBoundary: confirmed,
			}}
			for index, packet := range order.batches {
				rehearsal.apply(packet, deliveredAt.Add(time.Duration(index)*time.Minute))
			}
			if !reflect.DeepEqual(rehearsal.state, want) {
				t.Fatalf("replayed state: %+v, want %+v", rehearsal.state, want)
			}
			if last := deliveredAt.Add(time.Duration(len(order.batches)-1) * time.Minute); !rehearsal.lastReceivedAt.Equal(last) {
				t.Fatalf("last delivery time: %s, want %s", rehearsal.lastReceivedAt, last)
			}
		})
	}
}
