package healthweight

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strings"
	"time"
)

const (
	MaxHistoryLimit = 100
	MaxBatchChanges = 100
)

var (
	ErrInvalidInput       = errors.New("invalid weight sync input")
	ErrRevisionConflict   = errors.New("weight sync revision conflict")
	ErrSyncDisabled       = errors.New("weight sync is disabled")
	ErrSourceConflict     = errors.New("different weight sync source")
	ErrDeletedMeasurement = errors.New("weight measurement was deleted")

	uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

type Measurement struct {
	ID         string    `json:"id"`
	MeasuredAt time.Time `json:"measured_at"`
	Kilograms  float64   `json:"kilograms"`
}

type SyncState struct {
	Enabled      bool       `json:"enabled"`
	SourceID     *string    `json:"source_id"`
	Revision     int64      `json:"revision"`
	LastSyncedAt *time.Time `json:"last_synced_at"`
}

type Snapshot struct {
	Sync         SyncState     `json:"sync"`
	Latest       *Measurement  `json:"latest"`
	Measurements []Measurement `json:"measurements"`
	HasMore      bool          `json:"has_more"`
}

type SetSyncInput struct {
	Enabled      bool
	SourceID     string
	BaseRevision int64
}

type Batch struct {
	SourceID     string
	BaseRevision int64
	Upserts      []Measurement
	Deletes      []string
}

func (input SetSyncInput) validated() (SetSyncInput, error) {
	input.SourceID = strings.ToLower(input.SourceID)
	if input.BaseRevision < 0 ||
		(input.Enabled && !uuidPattern.MatchString(input.SourceID)) ||
		(!input.Enabled && input.SourceID != "") {
		return SetSyncInput{}, ErrInvalidInput
	}
	return input, nil
}

func (input Batch) validated() (Batch, error) {
	input.SourceID = strings.ToLower(input.SourceID)
	if !uuidPattern.MatchString(input.SourceID) || input.BaseRevision < 0 ||
		len(input.Upserts)+len(input.Deletes) > MaxBatchChanges {
		return Batch{}, ErrInvalidInput
	}
	validated := Batch{
		SourceID:     input.SourceID,
		BaseRevision: input.BaseRevision,
		Upserts:      make([]Measurement, 0, len(input.Upserts)),
		Deletes:      make([]string, 0, len(input.Deletes)),
	}
	seen := make(map[string]bool, len(input.Upserts)+len(input.Deletes))
	for _, measurement := range input.Upserts {
		measurement.ID = strings.ToLower(measurement.ID)
		if !uuidPattern.MatchString(measurement.ID) || seen[measurement.ID] ||
			!validMeasurementTime(measurement.MeasuredAt) ||
			measurement.Kilograms <= 0 || math.IsNaN(measurement.Kilograms) || math.IsInf(measurement.Kilograms, 0) {
			return Batch{}, ErrInvalidInput
		}
		measurement.MeasuredAt = measurement.MeasuredAt.UTC()
		seen[measurement.ID] = true
		validated.Upserts = append(validated.Upserts, measurement)
	}
	for _, id := range input.Deletes {
		id = strings.ToLower(id)
		if !uuidPattern.MatchString(id) || seen[id] {
			return Batch{}, ErrInvalidInput
		}
		seen[id] = true
		validated.Deletes = append(validated.Deletes, id)
	}
	return validated, nil
}

func validMeasurementTime(value time.Time) bool {
	utc := value.UTC()
	return !value.IsZero() && utc.Year() >= 1 && utc.Year() <= 9999
}

func operationHash(kind string, value any) ([sha256.Size]byte, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return [sha256.Size]byte{}, ErrInvalidInput
	}
	return sha256.Sum256(append([]byte(kind), encoded...)), nil
}
