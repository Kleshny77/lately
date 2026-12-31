package nutrition

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var initialSchema string

//go:embed schema_accounts.sql
var accountsSchema string

//go:embed schema_sync.sql
var syncSchema string

//go:embed schema_mcp_grants.sql
var mcpGrantsSchema string

//go:embed schema_product_nutrients.sql
var productNutrientsSchema string

//go:embed schema_product_nutrient_range.sql
var productNutrientRangeSchema string

//go:embed schema_product_composition.sql
var productCompositionSchema string

//go:embed schema_meal_composition.sql
var mealCompositionSchema string

//go:embed schema_receipts.sql
var receiptSchema string

//go:embed schema_product_identity.sql
var productIdentitySchema string

//go:embed schema_inventory.sql
var inventorySchema string

//go:embed schema_pending_stock.sql
var pendingStockSchema string

//go:embed schema_stock_counts.sql
var stockCountsSchema string

//go:embed schema_stock_adjustments.sql
var stockAdjustmentsSchema string

//go:embed schema_prepared_batches.sql
var preparedBatchesSchema string

//go:embed schema_prepared_portions.sql
var preparedPortionsSchema string

//go:embed schema_household_portions.sql
var householdPortionsSchema string

//go:embed schema_package_readings.sql
var packageReadingsSchema string

//go:embed schema_nutrient_search.sql
var nutrientSearchSchema string

//go:embed schema_external_nutrient_search.sql
var externalNutrientSearchSchema string

//go:embed schema_manual_stock_purchases.sql
var manualStockPurchasesSchema string

//go:embed schema_nutrient_search_retries.sql
var nutrientSearchRetriesSchema string

//go:embed schema_nutrient_source_attempts.sql
var nutrientSourceAttemptsSchema string

//go:embed schema_meal_protein_estimates.sql
var mealProteinEstimatesSchema string

//go:embed schema_nutrient_source_deferral.sql
var nutrientSourceDeferralSchema string

//go:embed schema_voice_meal.sql
var voiceMealSchema string

//go:embed schema_voice_meal_revision.sql
var voiceMealRevisionSchema string

//go:embed schema_telegram_launches.sql
var telegramLaunchesSchema string

//go:embed schema_mcp_diary_grant.sql
var mcpDiaryGrantSchema string

//go:embed schema_stock_meal_timing.sql
var stockMealTimingSchema string

//go:embed schema_stock_lot_expiry.sql
var stockLotExpirySchema string

//go:embed schema_meal_consumed_at.sql
var mealConsumedAtSchema string

//go:embed schema_replace_meal_stock_debit.sql
var replaceMealStockDebitSchema string

//go:embed schema_mcp_habits_grant.sql
var mcpHabitsGrantSchema string

//go:embed schema_mcp_weight_grant.sql
var mcpWeightGrantSchema string

//go:embed schema_food_day_nights.sql
var foodDayNightsSchema string

//go:embed schema_food_day_preferences.sql
var foodDayPreferencesSchema string

//go:embed schema_prepared_portion_nutrients.sql
var preparedPortionNutrientsSchema string

//go:embed schema_mcp_repeat_cooking_grant.sql
var mcpRepeatCookingGrantSchema string

//go:embed schema_nutrient_confirmation.sql
var nutrientConfirmationSchema string

//go:embed schema_stock_package_operations.sql
var stockPackageOperationsSchema string

//go:embed schema_component_stock_meals.sql
var componentStockMealsSchema string

//go:embed schema_lot_composition.sql
var lotCompositionSchema string

//go:embed schema_meal_stock_portion.sql
var mealStockPortionSchema string

var (
	ErrNotFound               = errors.New("meal not found")
	ErrOperationReuse         = errors.New("operation ID was already used for another command")
	ErrMealProteinConflict    = errors.New("composition version and manual protein cannot both be set")
	ErrInvalidVoiceTranscript = errors.New("invalid voice transcript")
	ErrInvalidMealConsumedAt  = errors.New("invalid meal consumption time")
)

type VersionConflict struct{ Current Meal }

func (VersionConflict) Error() string { return "meal version has changed" }

type Meal struct {
	ID                   string            `json:"id"`
	Name                 string            `json:"name"`
	Date                 string            `json:"date"`
	RecordedAt           time.Time         `json:"recorded_at"`
	ConsumedAt           *time.Time        `json:"consumed_at,omitempty"`
	Grams                int               `json:"grams,omitempty"`
	ProteinMgPer100g     *int              `json:"protein_mg_per_100g"`
	ProteinMg            *int              `json:"protein_mg"`
	Revision             int64             `json:"revision"`
	CompositionVersionID *string           `json:"composition_version_id,omitempty"`
	PreparedPortion      *PreparedPortion  `json:"prepared_portion,omitempty"`
	HouseholdPortion     *HouseholdPortion `json:"household_portion,omitempty"`
	ProductID            *string           `json:"product_id,omitempty"`
	ProteinEstimate      *ProteinEstimate  `json:"protein_estimate,omitempty"`
	EstimatedProteinMg   *AmountRange      `json:"estimated_protein_mg,omitempty"`
}

type CreateMeal struct {
	SourceLotID             string           `json:"-"`
	Name                    string           `json:"name"`
	Date                    string           `json:"date"`
	ConsumedAt              *time.Time       `json:"consumed_at,omitempty"`
	Grams                   int              `json:"grams"`
	ProteinMgPer100g        *int             `json:"protein_mg_per_100g"`
	CompositionVersionID    *string          `json:"composition_version_id,omitempty"`
	StockDebit              *StockDebit      `json:"stock_debit,omitempty"`
	StockDebitPendingReason *string          `json:"stock_debit_pending_reason,omitempty"`
	ProductID               *string          `json:"product_id,omitempty"`
	ProteinEstimate         *ProteinEstimate `json:"protein_estimate,omitempty"`
	VoiceTranscript         *string          `json:"voice_transcript,omitempty"`
}

type CorrectPortion struct {
	Revision        int64   `json:"revision"`
	Grams           int     `json:"grams"`
	VoiceTranscript *string `json:"voice_transcript,omitempty"`
}

type Summary struct {
	Date               string       `json:"date"`
	MealCount          int64        `json:"meal_count"`
	ProteinCount       int64        `json:"meals_with_protein"`
	KnownProtein       *int64       `json:"known_protein_mg"`
	EstimatedProteinMg *AmountRange `json:"estimated_protein_mg,omitempty"`
	TotalProteinMg     *AmountRange `json:"total_protein_mg,omitempty"`
}

type Store struct {
	db                  *pgxpool.Pool
	stockLocation       *time.Location
	nutrientReportCache nutrientReportCache
}

func NewStore(db *pgxpool.Pool) *Store { return NewStoreWithStockLocation(db, time.UTC) }

func NewStoreWithStockLocation(db *pgxpool.Pool, location *time.Location) *Store {
	if location == nil {
		location = time.UTC
	}
	return &Store{db: db, stockLocation: location}
}

func (s *Store) Migrate(ctx context.Context) error {
	return pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// Only one instance of the server runs schema changes at a time.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7351201906883141)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version integer PRIMARY KEY)`); err != nil {
			return err
		}
		var version int
		if err := tx.QueryRow(ctx, `SELECT COALESCE(max(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
			return err
		}
		migrations := [...]string{
			initialSchema, accountsSchema, syncSchema, mcpGrantsSchema, productNutrientsSchema, productNutrientRangeSchema,
			productCompositionSchema, mealCompositionSchema, receiptSchema, productIdentitySchema, inventorySchema,
			pendingStockSchema, stockCountsSchema, stockAdjustmentsSchema, preparedBatchesSchema, preparedPortionsSchema,
			householdPortionsSchema, packageReadingsSchema, nutrientSearchSchema, externalNutrientSearchSchema,
			manualStockPurchasesSchema, nutrientSearchRetriesSchema, nutrientSourceAttemptsSchema, mealProteinEstimatesSchema,
			nutrientSourceDeferralSchema, voiceMealSchema, voiceMealRevisionSchema, telegramLaunchesSchema,
			mcpDiaryGrantSchema, stockMealTimingSchema, stockLotExpirySchema, mealConsumedAtSchema,
			replaceMealStockDebitSchema, mcpHabitsGrantSchema, mcpWeightGrantSchema, foodDayNightsSchema, foodDayPreferencesSchema,
			preparedPortionNutrientsSchema, mcpRepeatCookingGrantSchema, nutrientConfirmationSchema, stockPackageOperationsSchema,
			componentStockMealsSchema, lotCompositionSchema, mealStockPortionSchema,
		}
		if version < 0 || version > len(migrations) {
			return fmt.Errorf("unsupported schema version %d", version)
		}
		for index, migration := range migrations[version:] {
			nextVersion := version + index + 1
			if _, err := tx.Exec(ctx, migration); err != nil {
				return fmt.Errorf("apply schema version %d: %w", nextVersion, err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, nextVersion); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) EnsureAccount(ctx context.Context, account string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO accounts (id) VALUES ($1) ON CONFLICT DO NOTHING`, account)
	return err
}

const weightMealColumns = `id::text, name, to_char(event_date, 'YYYY-MM-DD'), recorded_at, grams, protein_mg_per_100g, revision, composition_version_id::text`
const preparedMealColumns = weightMealColumns + `, prepared_batch_id::text, prepared_fraction_numerator, prepared_fraction_denominator, prepared_protein_mg`
const absentMealProductColumns = `, NULL::text, NULL::integer, NULL::text`
const absentMealConsumedAtColumn = `, NULL::timestamptz`
const newPreparedMealColumns = preparedMealColumns + `, NULL::jsonb` + absentMealProductColumns + absentMealConsumedAtColumn
const householdMealColumns = preparedMealColumns + `, household_portion`
const productMealColumns = householdMealColumns + `, product_id::text, protein_estimate_mg_per_100g, protein_estimate_source_url`
const mealColumns = productMealColumns + `, consumed_at`
const newWeightMealColumns = weightMealColumns + `, NULL::text, NULL::bigint, NULL::bigint, NULL::integer, NULL::jsonb` + absentMealProductColumns + absentMealConsumedAtColumn

func readMeal(row pgx.Row, trailingColumns ...any) (Meal, error) {
	var meal Meal
	var grams, preparedProtein, estimatedProtein *int
	var batchID, estimateSource *string
	var numerator, denominator *int64
	columns := []any{&meal.ID, &meal.Name, &meal.Date, &meal.RecordedAt, &grams, &meal.ProteinMgPer100g, &meal.Revision,
		&meal.CompositionVersionID, &batchID, &numerator, &denominator, &preparedProtein, &meal.HouseholdPortion,
		&meal.ProductID, &estimatedProtein, &estimateSource, &meal.ConsumedAt}
	err := row.Scan(append(columns, trailingColumns...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return Meal{}, ErrNotFound
	}
	if err != nil {
		return Meal{}, err
	}
	meal.RecordedAt = meal.RecordedAt.UTC()
	if meal.ConsumedAt != nil {
		meal.ConsumedAt = new(meal.ConsumedAt.UTC())
	}
	if grams != nil {
		meal.Grams = *grams
	}
	if batchID != nil {
		meal.PreparedPortion = &PreparedPortion{BatchID: *batchID, Fraction: PreparedBatchFraction{Numerator: *numerator, Denominator: *denominator}}
		meal.ProteinMg = preparedProtein
	} else if grams != nil && meal.ProteinMgPer100g != nil {
		meal.ProteinMg = new(int(measuredProtein(meal.Grams, *meal.ProteinMgPer100g)))
	}
	if estimatedProtein != nil && estimateSource != nil {
		meal.ProteinEstimate = &ProteinEstimate{ProteinMgPer100g: estimatedProtein, SourceURL: *estimateSource}
		if grams != nil {
			estimate := measuredProtein(*grams, *estimatedProtein)
			meal.EstimatedProteinMg = &AmountRange{Min: estimate, Max: estimate}
		}
	}
	return meal, nil
}

const maxVoiceTranscriptRunes = 2000

func validateVoiceTranscript(transcript *string) error {
	if transcript == nil {
		return nil
	}
	text := *transcript
	if !utf8.ValidString(text) || utf8.RuneCountInString(text) > maxVoiceTranscriptRunes ||
		strings.ContainsRune(text, 0) || strings.TrimSpace(text) == "" {
		return ErrInvalidVoiceTranscript
	}
	return nil
}

func (s *Store) Create(ctx context.Context, account, operation string, input CreateMeal) (Meal, error) {
	return s.createMeal(ctx, account, operation, input, false)
}

func (s *Store) CreateStockMeal(ctx context.Context, account, operation string, input CreateMeal) (Meal, error) {
	if input.StockDebit == nil && input.StockDebitPendingReason == nil {
		return Meal{}, InvalidStockInput{Field: "stock_debit"}
	}
	return s.createMeal(ctx, account, operation, input, true)
}

const createMealOperation = "create_meal"

func (s *Store) StockMealRecording(ctx context.Context, account, operation string, input CreateMeal) (*Meal, error) {
	if input.StockDebit == nil && input.StockDebitPendingReason == nil {
		return nil, InvalidStockInput{Field: "stock_debit"}
	}
	input, _, err := normalizeMealCreation(input)
	if err != nil {
		return nil, err
	}
	fingerprint, err := mealOperationFingerprint(createMealOperation, input)
	if err != nil {
		return nil, err
	}
	meal, err := readMealOperation[Meal](ctx, s.db, account, operation, fingerprint)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &meal, nil
}

// NormalizeMealConsumedAt applies the range and precision used to store an exact time of eating.
func NormalizeMealConsumedAt(at *time.Time) (*time.Time, error) {
	if at == nil {
		return nil, nil
	}
	consumedAt := at.UTC().Truncate(time.Microsecond)
	if consumedAt.IsZero() || consumedAt.Year() < 1 || consumedAt.Year() > 9999 {
		return nil, ErrInvalidMealConsumedAt
	}
	return &consumedAt, nil
}

func normalizeMealCreation(input CreateMeal) (CreateMeal, pgtype.UUID, error) {
	if err := validateVoiceTranscript(input.VoiceTranscript); err != nil {
		return input, pgtype.UUID{}, err
	}
	consumedAt, err := NormalizeMealConsumedAt(input.ConsumedAt)
	if err != nil {
		return input, pgtype.UUID{}, err
	}
	input.ConsumedAt = consumedAt
	if input.StockDebitPendingReason != nil &&
		(input.StockDebit != nil || !validPendingStockReason(*input.StockDebitPendingReason)) {
		return input, pgtype.UUID{}, InvalidStockInput{Field: "stock_debit_pending_reason"}
	}
	if input.StockDebit != nil {
		if err := input.StockDebit.validate("stock_debit."); err != nil {
			return input, pgtype.UUID{}, err
		}
	}
	productID, err := normalizeMealProduct(input.ProductID, input.ProteinEstimate, input.ProteinMgPer100g, input.CompositionVersionID)
	if err != nil {
		return input, pgtype.UUID{}, err
	}
	input.ProductID = productID
	var version pgtype.UUID
	if input.CompositionVersionID != nil {
		if input.ProteinMgPer100g != nil {
			return input, pgtype.UUID{}, ErrMealProteinConflict
		}
		if err := version.Scan(*input.CompositionVersionID); err != nil {
			return input, pgtype.UUID{}, ErrProductCompositionNotFound
		}
	}
	return input, version, nil
}

func (s *Store) createMeal(ctx context.Context, account, operation string, input CreateMeal, checkLotProduct bool) (Meal, error) {
	input, version, err := normalizeMealCreation(input)
	if err != nil {
		return Meal{}, err
	}
	var intent any = input
	if input.SourceLotID != "" {
		id, ok := canonicalUUID(input.SourceLotID)
		if !ok || input.StockDebit != nil || input.StockDebitPendingReason != nil || input.ProductID == nil {
			return Meal{}, InvalidStockInput{Field: "source_lot_id"}
		}
		input.SourceLotID = id
		intent = struct {
			CreateMeal
			Lot string `json:"source_lot_id"`
		}{input, id}
	}
	return s.apply(ctx, account, operation, createMealOperation, intent, syncUpsert, func(tx pgx.Tx) (Meal, error) {
		meal, err := insertRecordedWeightMeal(ctx, tx, account, input, version)
		if err != nil {
			return Meal{}, err
		}
		if input.StockDebit != nil {
			if err := recordStockDebit(ctx, tx, account, meal.ID, *input.StockDebit, checkLotProduct); err != nil {
				return Meal{}, err
			}
			if meal.ConsumedAt != nil {
				if err := recordCreatedStockDebitTiming(ctx, tx, account, meal.ID, input.StockDebit.LotID, *meal.ConsumedAt); err != nil {
					return Meal{}, err
				}
			}
			if input.StockDebit.QuantityUnit == "g" && input.StockDebit.QuantityMilli == int64(meal.Grams)*1000 {
				if err := setStockDebitFollowsPortion(ctx, tx, account, meal.ID, true); err != nil {
					return Meal{}, err
				}
			}
		}
		if input.StockDebitPendingReason != nil {
			_, err := tx.Exec(ctx, `INSERT INTO meal_pending_stock_debits (account_id, meal_id, reason)
				VALUES ($1, $2, $3)`, account, meal.ID, *input.StockDebitPendingReason)
			if err != nil {
				return Meal{}, err
			}
		}
		return meal, nil
	})
}

func insertRecordedWeightMeal(ctx context.Context, tx pgx.Tx, account string, input CreateMeal, version pgtype.UUID) (Meal, error) {
	meal, err := insertWeightMeal(ctx, tx, account, input, version)
	if err != nil {
		return Meal{}, err
	}
	if input.ConsumedAt != nil {
		if _, err := tx.Exec(ctx, `UPDATE meals SET consumed_at=$3 WHERE account_id=$1 AND id=$2`,
			account, meal.ID, input.ConsumedAt); err != nil {
			return Meal{}, err
		}
		meal.ConsumedAt = input.ConsumedAt
	}
	if input.VoiceTranscript != nil {
		if _, err := tx.Exec(ctx, `UPDATE meals SET voice_transcript=$3 WHERE account_id=$1 AND id=$2`,
			account, meal.ID, *input.VoiceTranscript); err != nil {
			return Meal{}, err
		}
	}
	return meal, nil
}

func insertWeightMeal(ctx context.Context, tx pgx.Tx, account string, input CreateMeal, version pgtype.UUID) (Meal, error) {
	if input.ProductID != nil {
		source, err := mealLabelSource(ctx, tx, account, input)
		if err != nil {
			return Meal{}, err
		}
		density, estimateURL := source.estimateFields()
		meal, err := readMeal(tx.QueryRow(ctx, `INSERT INTO meals
			(account_id, name, event_date, grams, protein_mg_per_100g, composition_version_id,
				product_id, protein_estimate_mg_per_100g, protein_estimate_source_url)
			VALUES ($1,$2,$3::text::date,$4,$5,$6,$7,$8,$9) RETURNING `+productMealColumns+absentMealConsumedAtColumn,
			account, input.Name, input.Date, input.Grams, source.exact, source.versionID, input.ProductID, density, estimateURL))
		if err == nil && source.sourceLot != "" {
			_, err = tx.Exec(ctx, `UPDATE meals SET source_lot_id=$3 WHERE account_id=$1 AND id=$2`, account, meal.ID, source.sourceLot)
		}
		return meal, err
	}
	protein := input.ProteinMgPer100g
	if version.Valid {
		var err error
		protein, err = mealCompositionProtein(ctx, tx, account, version)
		if err != nil {
			return Meal{}, err
		}
	}
	return readMeal(tx.QueryRow(ctx, `INSERT INTO meals
		(account_id, name, event_date, grams, protein_mg_per_100g, composition_version_id)
		VALUES ($1,$2,$3::text::date,$4,$5,$6) RETURNING `+newWeightMealColumns,
		account, input.Name, input.Date, input.Grams, protein, version))
}

func (s *Store) Correct(ctx context.Context, account, operation, id string, input CorrectPortion) (Meal, error) {
	return s.correct(ctx, account, operation, id, input, true)
}

func (s *Store) CorrectWithoutInventory(ctx context.Context, account, operation, id string, input CorrectPortion) (Meal, error) {
	return s.correct(ctx, account, operation, id, input, false)
}

func (s *Store) correct(ctx context.Context, account, operation, id string, input CorrectPortion, canInventoryWrite bool) (Meal, error) {
	if err := validateVoiceTranscript(input.VoiceTranscript); err != nil {
		return Meal{}, err
	}
	return s.applyWithRevisionTranscript(ctx, account, operation, "correct_portion/"+id, input, syncUpsert, input.VoiceTranscript, func(tx pgx.Tx) (Meal, error) {
		row := tx.QueryRow(ctx, `UPDATE meals SET grams=$4, household_portion=NULL, revision=revision+1
			WHERE account_id=$1 AND id=$2 AND revision=$3 AND deleted_at IS NULL AND prepared_batch_id IS NULL RETURNING `+mealColumns,
			account, id, input.Revision, input.Grams)
		meal, err := readChangedMeal(ctx, tx, account, id, row)
		var conflict VersionConflict
		if errors.As(err, &conflict) && conflict.Current.PreparedPortion != nil {
			return Meal{}, ErrPreparedPortionRequiresFraction
		}
		if err != nil {
			return Meal{}, err
		}
		return meal, correctLinkedStockPortion(ctx, tx, account, id, meal.Grams, canInventoryWrite)
	})
}

func (s *Store) Delete(ctx context.Context, account, operation, id string, revision int64) error {
	_, err := s.apply(ctx, account, operation, "delete_meal/"+id, revision, syncDelete, func(tx pgx.Tx) (Meal, error) {
		row := tx.QueryRow(ctx, `UPDATE meals SET deleted_at=statement_timestamp(), revision=revision+1
			WHERE account_id=$1 AND id=$2 AND revision=$3 AND deleted_at IS NULL RETURNING `+mealColumns,
			account, id, revision)
		meal, err := readChangedMeal(ctx, tx, account, id, row)
		if err != nil {
			return Meal{}, err
		}
		if meal.PreparedPortion != nil {
			return meal, restorePreparedPortion(ctx, tx, account, *meal.PreparedPortion)
		}
		if err := restoreStockDebit(ctx, tx, account, id); err != nil {
			return Meal{}, err
		}
		return meal, restoreComponentStockDebits(ctx, tx, account, id)
	})
	return err
}

func readChangedMeal(ctx context.Context, tx pgx.Tx, account, id string, changed pgx.Row) (Meal, error) {
	meal, err := readMeal(changed)
	if !errors.Is(err, ErrNotFound) {
		return meal, err
	}
	current, err := readMeal(tx.QueryRow(ctx, `SELECT `+mealColumns+` FROM meals
		WHERE account_id=$1 AND id=$2 AND deleted_at IS NULL`, account, id))
	if err != nil {
		return Meal{}, err
	}
	return Meal{}, VersionConflict{Current: current}
}

// Meal mutations and stock debits take this lock before reading current state.
func lockAccountWrites(ctx context.Context, tx pgx.Tx, account string) error {
	var id string
	return tx.QueryRow(ctx, `SELECT id FROM accounts WHERE id=$1 FOR UPDATE`, account).Scan(&id)
}

func (s *Store) apply(ctx context.Context, account, operation, command string, input any, changeKind string, mutate func(pgx.Tx) (Meal, error)) (Meal, error) {
	return s.applyWithRevisionTranscript(ctx, account, operation, command, input, changeKind, nil, mutate)
}

func (s *Store) applyWithRevisionTranscript(ctx context.Context, account, operation, command string, input any, changeKind string, transcript *string, mutate func(pgx.Tx) (Meal, error)) (Meal, error) {
	return applyMealOperation(ctx, s, account, operation, command, input, changeKind, transcript, mutate, func(meal Meal) Meal { return meal })
}

func mealOperationFingerprint(command string, input any) ([sha256.Size]byte, error) {
	encoded, err := json.Marshal(input)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(append([]byte(command+"\n"), encoded...)), nil
}

type mealQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func readMealOperation[T any](ctx context.Context, db mealQueryer, account, operation string, fingerprint [sha256.Size]byte) (T, error) {
	var result T
	var previousFingerprint, snapshot []byte
	err := db.QueryRow(ctx, `SELECT fingerprint, response FROM meal_operations WHERE account_id=$1 AND operation_id=$2`,
		account, operation).Scan(&previousFingerprint, &snapshot)
	if err != nil {
		return result, err
	}
	if !bytes.Equal(previousFingerprint, fingerprint[:]) {
		return result, ErrOperationReuse
	}
	err = json.Unmarshal(snapshot, &result)
	return result, err
}

func applyMealOperation[T any](ctx context.Context, s *Store, account, operation, command string, input any, changeKind string,
	transcript *string, mutate func(pgx.Tx) (T, error), mealForChange func(T) Meal) (T, error) {
	var result T
	fingerprint, err := mealOperationFingerprint(command, input)
	if err != nil {
		return result, err
	}
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, account); err != nil {
			return err
		}
		previous, err := readMealOperation[T](ctx, tx, account, operation, fingerprint)
		if !errors.Is(err, pgx.ErrNoRows) {
			result = previous
			return err
		}
		result, err = mutate(tx)
		if err != nil {
			return err
		}
		snapshot, err := json.Marshal(result)
		if err != nil {
			return err
		}
		meal := mealForChange(result)
		var changeMeal []byte
		if changeKind == syncUpsert {
			changeMeal, err = json.Marshal(meal)
			if err != nil {
				return err
			}
			if err := saveMealRevision(ctx, tx, account, meal, changeMeal, transcript); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO meal_operations (account_id, operation_id, fingerprint, response) VALUES ($1, $2, $3, $4)`,
			account, operation, fingerprint[:], snapshot); err != nil {
			return err
		}
		return recordChange(ctx, tx, account, meal.ID, changeKind, changeMeal)
	})
	return result, err
}

func saveMealRevision(ctx context.Context, tx pgx.Tx, account string, meal Meal, snapshot []byte, transcript *string) error {
	if transcript != nil {
		_, err := tx.Exec(ctx, `INSERT INTO meal_revisions (account_id, meal_id, revision, snapshot, voice_transcript)
			VALUES ($1,$2,$3,$4,$5)`, account, meal.ID, meal.Revision, snapshot, *transcript)
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO meal_revisions (account_id, meal_id, revision, snapshot) VALUES ($1,$2,$3,$4)`,
		account, meal.ID, meal.Revision, snapshot)
	return err
}

func (s *Store) Meal(ctx context.Context, account, id string) (Meal, error) {
	return readMeal(s.db.QueryRow(ctx, `SELECT `+mealColumns+` FROM meals
		WHERE account_id=$1 AND id=$2 AND deleted_at IS NULL`, account, id))
}

func (s *Store) History(ctx context.Context, account, id string) ([]Meal, error) {
	rows, err := s.db.Query(ctx, `SELECT r.snapshot FROM meal_revisions r
		JOIN meals m ON (m.account_id, m.id) = (r.account_id, r.meal_id)
		WHERE r.account_id=$1 AND r.meal_id=$2 AND m.deleted_at IS NULL ORDER BY r.revision`, account, id)
	if err != nil {
		return nil, err
	}
	history, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Meal, error) {
		var meal Meal
		err := row.Scan(&meal)
		return meal, err
	})
	if err == nil && len(history) == 0 {
		return nil, ErrNotFound
	}
	return history, err
}

func (s *Store) Summary(ctx context.Context, account, date string) (Summary, error) {
	return summarizeCalendarMeals(ctx, s.db, account, date)
}

func summarizeCalendarMeals(ctx context.Context, db mealQueryer, account, date string) (Summary, error) {
	return summarizeMeals(ctx, db, account, date, "event_date = $2::text::date", date)
}

// Round each serving before summing so the total matches the visible entries.
const exactMealProteinSQL = `COALESCE(prepared_protein_mg, (grams::bigint*protein_mg_per_100g+50)/100)`
const measuredProteinEstimateSQL = `(grams::bigint*protein_estimate_mg_per_100g+50)/100`
const mealProteinContributionsSQL = exactMealProteinSQL + ` AS protein_mg,
	COALESCE(` + measuredProteinEstimateSQL + `, (household_portion #>> '{estimated_protein_mg,min}')::bigint) AS estimated_min,
	COALESCE(` + measuredProteinEstimateSQL + `, (household_portion #>> '{estimated_protein_mg,max}')::bigint) AS estimated_max`

const proteinSummarySQL = `
	count(protein_mg) AS meals_with_protein,
	sum(protein_mg)::bigint AS known_protein_mg,
	sum(estimated_min)::bigint AS estimated_min, sum(estimated_max)::bigint AS estimated_max,
	sum(COALESCE(protein_mg,estimated_min))::bigint AS total_min,
	sum(COALESCE(protein_mg,estimated_max))::bigint AS total_max`

func summarizeMeals(ctx context.Context, db mealQueryer, account, date, mealPredicate string, args ...any) (Summary, error) {
	result := Summary{Date: date}
	var estimatedMin, estimatedMax, totalMin, totalMax *int64
	err := db.QueryRow(ctx, `WITH contributions AS (
		SELECT `+mealProteinContributionsSQL+`
		FROM meals WHERE account_id=$1 AND deleted_at IS NULL AND `+mealPredicate+`
	)
	SELECT count(*), `+proteinSummarySQL+`
	FROM contributions`, append([]any{account}, args...)...).
		Scan(&result.MealCount, &result.ProteinCount, &result.KnownProtein, &estimatedMin, &estimatedMax, &totalMin, &totalMax)
	if err != nil {
		return Summary{}, err
	}
	result.EstimatedProteinMg = summaryProteinRange(estimatedMin, estimatedMax)
	result.TotalProteinMg = summaryProteinRange(totalMin, totalMax)
	return result, nil
}

func summaryProteinRange(min, max *int64) *AmountRange {
	if min == nil || max == nil {
		return nil
	}
	return &AmountRange{Min: *min, Max: *max}
}
