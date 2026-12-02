package nutrition

import (
	"bytes"
	"crypto/sha256"
	"reflect"
	"testing"
)

func TestUpgradeVoiceMealsFromVersionTwentyFive(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 25)
	store := NewStore(pool)
	const account = "legacy-voice-test"
	const operation = "create-before-voice"
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	command := CreateMeal{Name: "Plain tea", Date: "2026-11-23", Grams: 150}
	first, err := store.Create(ctx, account, operation, command)
	if err != nil {
		t.Fatal(err)
	}
	// The old command encoded the absent protein field as null and ended there.
	oldFingerprint := sha256.Sum256([]byte("create_meal\n" + `{"name":"Plain tea","date":"2026-11-23","grams":150,"protein_mg_per_100g":null}`))
	var storedFingerprint []byte
	if err := pool.QueryRow(ctx, `SELECT fingerprint FROM meal_operations WHERE account_id=$1 AND operation_id=$2`,
		account, operation).Scan(&storedFingerprint); err != nil || !bytes.Equal(storedFingerprint, oldFingerprint[:]) {
		t.Fatalf("legacy fingerprint changed: %x, err=%v", storedFingerprint, err)
	}

	before := snapshotMigrationData(t, pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var transcript *string
	var version int
	if err := pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations), voice_transcript
		FROM meals WHERE account_id=$1 AND id=$2`, account, first.ID).Scan(&version, &transcript); err != nil || version != latestNutritionTestSchema || transcript != nil {
		t.Fatalf("invalid legacy row after migration: version=%d, transcript=%v, err=%v", version, transcript, err)
	}
	replayed, err := store.Create(ctx, account, operation, command)
	if err != nil || !reflect.DeepEqual(replayed, first) {
		t.Fatalf("legacy replay changed: %+v, err=%v", replayed, err)
	}
	expectRecoverySnapshot(t, before, snapshotMigrationData(t, pool))
}

func TestUpgradeVoiceCorrectionFromVersionTwentySix(t *testing.T) {
	ctx := t.Context()
	pool := openNutritionTestPoolAtVersion(t, 26)
	store := NewStore(pool)
	const account = "legacy-correction-test"
	const operation = "correct-before-voice"
	const original = " Первоначальная фраза.\n "
	if err := store.EnsureAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	meal, err := store.Create(ctx, account, "create-voice", CreateMeal{
		Name: "Plain tea", Date: "2026-11-23", Grams: 250, VoiceTranscript: new(original),
	})
	if err != nil {
		t.Fatal(err)
	}
	command := CorrectPortion{Revision: 1, Grams: 125}
	corrected, err := correctPortionBeforeConsumedAt(ctx, store, account, operation, meal.ID, command)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := sha256.Sum256([]byte("correct_portion/" + meal.ID + "\n" + `{"revision":1,"grams":125}`))
	var saved []byte
	if err := pool.QueryRow(ctx, `SELECT fingerprint FROM meal_operations WHERE account_id=$1 AND operation_id=$2`,
		account, operation).Scan(&saved); err != nil || !bytes.Equal(saved, fingerprint[:]) {
		t.Fatalf("legacy correction fingerprint changed: %x, err=%v", saved, err)
	}
	before := snapshotMigrationData(t, pool)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	replayed, err := store.Correct(ctx, account, operation, meal.ID, command)
	if err != nil || !reflect.DeepEqual(replayed, corrected) {
		t.Fatalf("legacy correction replay changed: %+v, err=%v", replayed, err)
	}
	expectRecoverySnapshot(t, before, snapshotMigrationData(t, pool))
	var version, savedRevisionTexts int
	var createdText string
	err = pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM schema_migrations), voice_transcript,
		(SELECT count(voice_transcript) FROM meal_revisions WHERE account_id=$1 AND meal_id=$2)
		FROM meals WHERE account_id=$1 AND id=$2`, account, meal.ID).Scan(&version, &createdText, &savedRevisionTexts)
	if err != nil || version != latestNutritionTestSchema || createdText != original || savedRevisionTexts != 0 {
		t.Fatalf("invalid legacy transcript data: version=%d revision texts=%d err=%v", version, savedRevisionTexts, err)
	}
}
