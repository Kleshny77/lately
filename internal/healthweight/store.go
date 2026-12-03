package healthweight

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

const (
	schemaLockID = 7351201906883147
	stateFields  = "enabled, source_id::text, revision, last_synced_at"
)

type Store struct {
	db *pgxpool.Pool
}

func NewStore(db *pgxpool.Pool) *Store {
	return &Store{db: db}
}

func (s *Store) Migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", schemaLockID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
}

func (s *Store) Read(ctx context.Context, account string, from, before *time.Time, limit int) (Snapshot, error) {
	if limit < 1 || limit > MaxHistoryLimit ||
		(from != nil && !validMeasurementTime(*from)) ||
		(before != nil && !validMeasurementTime(*before)) ||
		(from != nil && before != nil && !from.Before(*before)) {
		return Snapshot{}, ErrInvalidInput
	}
	result := Snapshot{Measurements: []Measurement{}}
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		result.Sync, err = scanState(tx.QueryRow(ctx, "SELECT "+stateFields+" FROM health_weight_sync WHERE account_id = $1", account))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		latest, err := scanMeasurement(tx.QueryRow(ctx, `
			SELECT id::text, measured_at, kilograms
			FROM health_weight_measurements
			WHERE account_id = $1 AND measured_at IS NOT NULL
			  AND measured_at <= transaction_timestamp()
			ORDER BY measured_at DESC, id
			LIMIT 1`, account))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		result.Latest = &latest

		rows, err := tx.Query(ctx, `
			SELECT id::text, measured_at, kilograms
			FROM health_weight_measurements
			WHERE account_id = $1 AND measured_at IS NOT NULL
			  AND measured_at <= transaction_timestamp()
			  AND ($2::timestamptz IS NULL OR measured_at >= $2)
			  AND ($3::timestamptz IS NULL OR measured_at < $3)
			ORDER BY measured_at DESC, id
			LIMIT $4`, account, from, before, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			measurement, err := scanMeasurement(rows)
			if err != nil {
				return err
			}
			if len(result.Measurements) == limit {
				result.HasMore = true
				break
			}
			result.Measurements = append(result.Measurements, measurement)
		}
		rows.Close()
		return rows.Err()
	})
	if err != nil {
		return Snapshot{}, err
	}
	return result, nil
}

func (s *Store) SetSync(ctx context.Context, account string, input SetSyncInput) (SyncState, error) {
	input, err := input.validated()
	if err != nil {
		return SyncState{}, err
	}
	hash, err := operationHash("settings", input)
	if err != nil {
		return SyncState{}, err
	}

	var result SyncState
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO health_weight_sync (account_id)
			VALUES ($1) ON CONFLICT (account_id) DO NOTHING`, account); err != nil {
			return err
		}
		locked, err := lockState(ctx, tx, account)
		if err != nil {
			return err
		}
		if locked.replays(input.BaseRevision, hash[:]) {
			result = locked.SyncState
			return nil
		}
		if input.BaseRevision != locked.Revision {
			return ErrRevisionConflict
		}
		if input.Enabled && locked.SourceID != nil && *locked.SourceID != input.SourceID {
			return ErrSourceConflict
		}
		// An explicit setting must invalidate a pending request even if it
		// repeats the current enabled value.
		result, err = scanState(tx.QueryRow(ctx, `
			UPDATE health_weight_sync
			SET enabled = $2, source_id = COALESCE(source_id, NULLIF($3, '')::uuid),
			    revision = revision + 1, last_operation_hash = $4
			WHERE account_id = $1
			RETURNING `+stateFields, account, input.Enabled, input.SourceID, hash[:]))
		return err
	})
	if err != nil {
		return SyncState{}, err
	}
	return result, nil
}

func (s *Store) Apply(ctx context.Context, account string, input Batch) (SyncState, error) {
	input, err := input.validated()
	if err != nil {
		return SyncState{}, err
	}
	hash, err := operationHash("batch", input)
	if err != nil {
		return SyncState{}, err
	}

	var result SyncState
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		locked, err := lockState(ctx, tx, account)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSyncDisabled
		}
		if err != nil {
			return err
		}
		if !locked.Enabled {
			return ErrSyncDisabled
		}
		if locked.SourceID == nil || *locked.SourceID != input.SourceID {
			return ErrSourceConflict
		}
		if locked.replays(input.BaseRevision, hash[:]) {
			result = locked.SyncState
			return nil
		}
		if input.BaseRevision != locked.Revision {
			return ErrRevisionConflict
		}
		if err := applyChanges(ctx, tx, account, input); err != nil {
			return err
		}
		result, err = scanState(tx.QueryRow(ctx, `
			UPDATE health_weight_sync
			SET revision = revision + 1, last_synced_at = clock_timestamp(), last_operation_hash = $2
			WHERE account_id = $1
			RETURNING `+stateFields, account, hash[:]))
		return err
	})
	if err != nil {
		return SyncState{}, err
	}
	return result, nil
}

type lockedState struct {
	SyncState
	lastHash []byte
}

func lockState(ctx context.Context, tx pgx.Tx, account string) (lockedState, error) {
	// Settings and measurements share this row and revision so an earlier upload
	// can't apply after a setting change or another upload.
	var locked lockedState
	err := tx.QueryRow(ctx, `
		SELECT `+stateFields+`, last_operation_hash
		FROM health_weight_sync WHERE account_id = $1 FOR UPDATE`, account).
		Scan(&locked.Enabled, &locked.SourceID, &locked.Revision, &locked.LastSyncedAt, &locked.lastHash)
	return locked, err
}

func (state lockedState) replays(baseRevision int64, hash []byte) bool {
	return baseRevision == state.Revision-1 && bytes.Equal(state.lastHash, hash)
}

type scanner interface {
	Scan(dest ...any) error
}

func scanState(row scanner) (SyncState, error) {
	var state SyncState
	err := row.Scan(&state.Enabled, &state.SourceID, &state.Revision, &state.LastSyncedAt)
	return state, err
}

func scanMeasurement(row scanner) (Measurement, error) {
	var measurement Measurement
	err := row.Scan(&measurement.ID, &measurement.MeasuredAt, &measurement.Kilograms)
	return measurement, err
}

func applyChanges(ctx context.Context, tx pgx.Tx, account string, input Batch) error {
	if len(input.Upserts) > 0 {
		ids := make([]string, 0, len(input.Upserts))
		times := make([]time.Time, 0, len(input.Upserts))
		masses := make([]float64, 0, len(input.Upserts))
		for _, measurement := range input.Upserts {
			ids = append(ids, measurement.ID)
			times = append(times, measurement.MeasuredAt)
			masses = append(masses, measurement.Kilograms)
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO health_weight_measurements (account_id, id, measured_at, kilograms)
			SELECT $1, id::uuid, measured_at, kilograms
			FROM unnest($2::text[], $3::timestamptz[], $4::double precision[]) AS incoming(id, measured_at, kilograms)
			ON CONFLICT (account_id, id) DO UPDATE
			    SET measured_at = EXCLUDED.measured_at, kilograms = EXCLUDED.kilograms
			    WHERE health_weight_measurements.measured_at IS NOT NULL`, account, ids, times, masses)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != int64(len(input.Upserts)) {
			return ErrDeletedMeasurement
		}
	}
	if len(input.Deletes) == 0 {
		return nil
	}
	// A deleted UUID stays retired even if an old reading arrives in a newer
	// batch. Keep only the UUID, with neither timestamp nor weight.
	_, err := tx.Exec(ctx, `
		INSERT INTO health_weight_measurements (account_id, id)
		SELECT $1, id::uuid FROM unnest($2::text[]) AS removed(id)
		ON CONFLICT (account_id, id) DO UPDATE SET measured_at = NULL, kilograms = NULL`, account, input.Deletes)
	return err
}
