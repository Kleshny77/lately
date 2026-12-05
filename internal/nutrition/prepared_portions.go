package nutrition

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrInsufficientPreparedBatch       = errors.New("prepared batch has insufficient quantity")
	ErrPreparedFractionLimit           = errors.New("prepared fraction exceeds the exact representation limit")
	ErrPreparedPortionRequiresFraction = errors.New("prepared portion requires a fraction correction")
	ErrMealHasNoPreparedPortion        = errors.New("meal has no prepared portion")
	ErrPreparedBatchYieldUnknown       = errors.New("prepared batch yield is unknown")
)

const (
	maxPreparedFractionPart    = 9_007_199_254_740_991
	maxPreparedPortionRevision = maxPreparedFractionPart - 1
)

type CreatePreparedPortion struct {
	Date     string                `json:"date"`
	Basis    string                `json:"basis"`
	Fraction PreparedBatchFraction `json:"fraction"`
	Grams    *int                  `json:"grams,omitempty"`
}

type CorrectPreparedPortion struct {
	Revision int64                 `json:"revision"`
	Basis    string                `json:"basis"`
	Fraction PreparedBatchFraction `json:"fraction"`
	Grams    *int                  `json:"grams,omitempty"`
}

type PreparedPortion struct {
	BatchID  string                `json:"batch_id"`
	Fraction PreparedBatchFraction `json:"fraction"`
}

func (fraction PreparedBatchFraction) rational() *big.Rat {
	return big.NewRat(fraction.Numerator, fraction.Denominator)
}

func checkedPreparedFraction(value *big.Rat) (PreparedBatchFraction, error) {
	num, denom := value.Num(), value.Denom()
	if !num.IsInt64() || !denom.IsInt64() || num.Int64() > maxPreparedFractionPart || denom.Int64() > maxPreparedFractionPart {
		return PreparedBatchFraction{}, ErrPreparedFractionLimit
	}
	return PreparedBatchFraction{Numerator: num.Int64(), Denominator: denom.Int64()}, nil
}

func normalizePreparedFraction(basis string, fraction PreparedBatchFraction) (PreparedBatchFraction, error) {
	switch {
	case basis != "whole" && basis != "remaining":
		return PreparedBatchFraction{}, InvalidStockInput{Field: "basis"}
	case fraction.Numerator < 1 || fraction.Numerator > fraction.Denominator || fraction.Denominator > maxPreparedFractionPart:
		return PreparedBatchFraction{}, InvalidStockInput{Field: "fraction"}
	}
	// Reducing valid positive input cannot increase the denominator.
	return checkedPreparedFraction(fraction.rational())
}

func normalizePreparedPortionMeasure(basis string, fraction PreparedBatchFraction, grams *int) (PreparedBatchFraction, error) {
	if grams == nil {
		return normalizePreparedFraction(basis, fraction)
	}
	switch {
	case *grams < 1 || *grams > maxPreparedBatchYieldGrams:
		return PreparedBatchFraction{}, InvalidStockInput{Field: "grams"}
	case basis != "":
		return PreparedBatchFraction{}, InvalidStockInput{Field: "basis"}
	case fraction != (PreparedBatchFraction{}):
		return PreparedBatchFraction{}, InvalidStockInput{Field: "fraction"}
	default:
		return fraction, nil
	}
}

func allocatePreparedPortion(batch PreparedBatch, available *big.Rat, basis string, fraction PreparedBatchFraction, grams *int) (PreparedBatchFraction, PreparedBatchFraction, error) {
	if grams != nil {
		if batch.YieldGrams == nil {
			return PreparedBatchFraction{}, PreparedBatchFraction{}, ErrPreparedBatchYieldUnknown
		}
		basis = "whole"
		fraction = PreparedBatchFraction{Numerator: int64(*grams), Denominator: int64(*batch.YieldGrams)}
	}
	return allocatePreparedFraction(available, basis, fraction)
}

func allocatePreparedFraction(available *big.Rat, basis string, requested PreparedBatchFraction) (consumed, remaining PreparedBatchFraction, err error) {
	eaten := requested.rational()
	if basis == "remaining" {
		eaten.Mul(eaten, available)
	}
	if eaten.Sign() == 0 || eaten.Cmp(available) > 0 {
		return PreparedBatchFraction{}, PreparedBatchFraction{}, ErrInsufficientPreparedBatch
	}
	consumed, err = checkedPreparedFraction(eaten)
	if err != nil {
		return PreparedBatchFraction{}, PreparedBatchFraction{}, err
	}
	remaining, err = checkedPreparedFraction(new(big.Rat).Sub(available, eaten))
	return consumed, remaining, err
}

func (s *Store) CreatePreparedPortion(ctx context.Context, account, operation, batchID string, input CreatePreparedPortion) (Meal, error) {
	date, err := time.Parse(time.DateOnly, input.Date)
	if err != nil || date.Year() < 1 || date.Format(time.DateOnly) != input.Date {
		return Meal{}, InvalidStockInput{Field: "date"}
	}
	input.Fraction, err = normalizePreparedPortionMeasure(input.Basis, input.Fraction, input.Grams)
	if err != nil {
		return Meal{}, err
	}
	batchID, valid := canonicalUUID(batchID)
	if !valid {
		return Meal{}, ErrPreparedBatchNotFound
	}
	meal, err := s.apply(ctx, account, operation, "create_prepared_portion/"+batchID, input, syncUpsert, func(tx pgx.Tx) (Meal, error) {
		batch, err := readPreparedBatchHeader(ctx, tx, account, batchID)
		if err != nil {
			return Meal{}, err
		}
		absolute, stored, err := allocatePreparedPortion(batch, batch.RemainingFraction.rational(), input.Basis, input.Fraction, input.Grams)
		if err != nil {
			return Meal{}, err
		}
		if err := checkPreparedPortionDenominators(ctx, tx, account, batchID, nil, absolute.Denominator); err != nil {
			return Meal{}, err
		}
		if err := updatePreparedRemainder(ctx, tx, account, batchID, stored); err != nil {
			return Meal{}, err
		}

		eaten := absolute.rational()
		grams := preparedPortionGrams(batch.YieldGrams, eaten)
		protein, nutrients, err := calculatePreparedPortionNutrients(ctx, tx, account, batchID, eaten)
		if err != nil {
			return Meal{}, err
		}
		meal, err := readMeal(tx.QueryRow(ctx, `INSERT INTO meals
			(account_id, name, event_date, grams, prepared_batch_id, prepared_fraction_numerator,
			 prepared_fraction_denominator, prepared_protein_mg)
			VALUES ($1, $2, $3::text::date, $4, $5, $6, $7, $8) RETURNING `+newPreparedMealColumns,
			account, batch.Name, input.Date, grams, batchID, absolute.Numerator, absolute.Denominator, protein))
		if err != nil {
			return Meal{}, err
		}
		return meal, savePreparedPortionNutrients(ctx, tx, account, meal, nutrients)
	})
	if err != nil {
		return Meal{}, err
	}
	return meal, nil
}

func (s *Store) CorrectPreparedPortion(ctx context.Context, account, operation, mealID string, input CorrectPreparedPortion) (Meal, error) {
	if input.Revision < 1 || input.Revision > maxPreparedPortionRevision {
		return Meal{}, InvalidStockInput{Field: "revision"}
	}
	fraction, err := normalizePreparedPortionMeasure(input.Basis, input.Fraction, input.Grams)
	if err != nil {
		return Meal{}, err
	}
	input.Fraction = fraction
	mealID, valid := canonicalUUID(mealID)
	if !valid {
		return Meal{}, ErrNotFound
	}
	meal, err := s.apply(ctx, account, operation, "correct_prepared_portion/"+mealID, input, syncUpsert, func(tx pgx.Tx) (Meal, error) {
		current, err := readMeal(tx.QueryRow(ctx, `SELECT `+mealColumns+` FROM meals
			WHERE account_id=$1 AND id=$2 AND deleted_at IS NULL`, account, mealID))
		if err != nil {
			return Meal{}, err
		}
		previous := current.PreparedPortion
		if previous == nil {
			return Meal{}, ErrMealHasNoPreparedPortion
		}
		if current.Revision != input.Revision {
			return Meal{}, VersionConflict{Current: current}
		}
		batch, err := readPreparedBatchHeader(ctx, tx, account, previous.BatchID)
		if err != nil {
			return Meal{}, err
		}

		available := new(big.Rat).Add(batch.RemainingFraction.rational(), previous.Fraction.rational())
		absolute, remainder, err := allocatePreparedPortion(batch, available, input.Basis, input.Fraction, input.Grams)
		if err != nil {
			return Meal{}, err
		}
		if err := checkPreparedPortionDenominators(ctx, tx, account, batch.ID, &mealID, absolute.Denominator); err != nil {
			return Meal{}, err
		}
		if err := updatePreparedRemainder(ctx, tx, account, batch.ID, remainder); err != nil {
			return Meal{}, err
		}

		eaten := absolute.rational()
		grams := preparedPortionGrams(batch.YieldGrams, eaten)
		protein, nutrients, err := calculatePreparedPortionNutrients(ctx, tx, account, batch.ID, eaten)
		if err != nil {
			return Meal{}, err
		}
		row := tx.QueryRow(ctx, `UPDATE meals SET grams=$3, prepared_fraction_numerator=$4,
			prepared_fraction_denominator=$5, prepared_protein_mg=$6, revision=revision+1
			WHERE account_id=$1 AND id=$2 AND revision=$7 AND deleted_at IS NULL RETURNING `+mealColumns,
			account, mealID, grams, absolute.Numerator, absolute.Denominator, protein, input.Revision)
		meal, err := readChangedMeal(ctx, tx, account, mealID, row)
		if err != nil {
			return Meal{}, err
		}
		return meal, savePreparedPortionNutrients(ctx, tx, account, meal, nutrients)
	})
	if err != nil {
		return Meal{}, err
	}
	return meal, nil
}

func checkPreparedPortionDenominators(ctx context.Context, tx pgx.Tx, account, batchID string, replacedMealID *string, newDenominator int64) error {
	rows, err := tx.Query(ctx, `SELECT prepared_fraction_denominator FROM meals
		WHERE account_id=$1 AND prepared_batch_id=$2 AND deleted_at IS NULL AND id IS DISTINCT FROM $3::uuid`,
		account, batchID, replacedMealID)
	if err != nil {
		return err
	}
	defer rows.Close()

	// A bound on the common denominator keeps every future restoration
	// representable even if meals are deleted in a different order.
	lcm := big.NewInt(newDenominator)
	var divisor, gcd big.Int
	for rows.Next() {
		var denominator int64
		if err := rows.Scan(&denominator); err != nil {
			return err
		}
		divisor.SetInt64(denominator)
		gcd.GCD(nil, nil, lcm, &divisor)
		lcm.Quo(lcm, &gcd).Mul(lcm, &divisor)
		if !lcm.IsInt64() || lcm.Int64() > maxPreparedFractionPart {
			return ErrPreparedFractionLimit
		}
	}
	return rows.Err()
}

func updatePreparedRemainder(ctx context.Context, tx pgx.Tx, account, batchID string, remainder PreparedBatchFraction) error {
	_, err := tx.Exec(ctx, `UPDATE prepared_batches SET remaining_numerator=$3, remaining_denominator=$4
		WHERE account_id=$1 AND id=$2`, account, batchID, remainder.Numerator, remainder.Denominator)
	return err
}

func restorePreparedPortion(ctx context.Context, tx pgx.Tx, account string, portion PreparedPortion) error {
	batch, err := readPreparedBatchHeader(ctx, tx, account, portion.BatchID)
	if err != nil {
		return err
	}
	remainder := batch.RemainingFraction.rational()
	remainder.Add(remainder, portion.Fraction.rational())
	if remainder.Num().Cmp(remainder.Denom()) > 0 {
		return errors.New("prepared batch restoration exceeds the whole batch")
	}
	stored, err := checkedPreparedFraction(remainder)
	if err != nil {
		return err
	}
	return updatePreparedRemainder(ctx, tx, account, portion.BatchID, stored)
}

func preparedPortionGrams(yield *int, eaten *big.Rat) *int {
	if yield == nil {
		return nil
	}
	value := new(big.Rat).Mul(big.NewRat(int64(*yield), 1), eaten)
	grams := int(roundPreparedAmount(value).Int64())
	if grams == 0 {
		return nil
	}
	return &grams
}

// Amounts are nonnegative and each visible serving rounds halfway up once.
func roundPreparedAmount(value *big.Rat) *big.Int {
	var numerator, denominator big.Int
	numerator.Lsh(value.Num(), 1)
	numerator.Add(&numerator, value.Denom())
	denominator.Lsh(value.Denom(), 1)
	return numerator.Quo(&numerator, &denominator)
}
