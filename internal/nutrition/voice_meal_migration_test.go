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
		FROM meals WHERE account_id=$1 AND id=$2`, account, first.ID).Scan(&version, &transcript); err != nil || version != 26 || transcript != nil {
		t.Fatalf("invalid legacy row after migration: version=%d, transcript=%v, err=%v", version, transcript, err)
	}
	replayed, err := store.Create(ctx, account, operation, command)
	if err != nil || !reflect.DeepEqual(replayed, first) {
		t.Fatalf("legacy replay changed: %+v, err=%v", replayed, err)
	}
	expectRecoverySnapshot(t, before, snapshotMigrationData(t, pool))
}
