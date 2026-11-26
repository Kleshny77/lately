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
)

const maxPreparedFractionPart = 9_007_199_254_740_991

type CreatePreparedPortion struct {
	Date     string                `json:"date"`
	Basis    string                `json:"basis"`
	Fraction PreparedBatchFraction `json:"fraction"`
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

func normalizePreparedPortion(input CreatePreparedPortion) (CreatePreparedPortion, error) {
	date, err := time.Parse(time.DateOnly, input.Date)
	fraction := input.Fraction
	switch {
	case err != nil || date.Year() < 1 || date.Format(time.DateOnly) != input.Date:
		return CreatePreparedPortion{}, InvalidStockInput{Field: "date"}
	case input.Basis != "whole" && input.Basis != "remaining":
		return CreatePreparedPortion{}, InvalidStockInput{Field: "basis"}
	case fraction.Numerator < 1 || fraction.Numerator > fraction.Denominator || fraction.Denominator > maxPreparedFractionPart:
		return CreatePreparedPortion{}, InvalidStockInput{Field: "fraction"}
	}
	// Reducing valid positive input cannot increase the denominator.
	input.Fraction, err = checkedPreparedFraction(fraction.rational())
	return input, err
}

func (s *Store) CreatePreparedPortion(ctx context.Context, account, operation, batchID string, input CreatePreparedPortion) (Meal, error) {
	input, err := normalizePreparedPortion(input)
	if err != nil {
		return Meal{}, err
	}
	batchID, valid := canonicalPreparedBatchUUID(batchID)
	if !valid {
		return Meal{}, ErrPreparedBatchNotFound
	}
	meal, err := s.apply(ctx, account, operation, "create_prepared_portion/"+batchID, input, syncUpsert, func(tx pgx.Tx) (Meal, error) {
		batch, err := readPreparedBatchHeader(ctx, tx, account, batchID)
		if err != nil {
			return Meal{}, err
		}
		remainder := batch.RemainingFraction.rational()
		eaten := input.Fraction.rational()
		if input.Basis == "remaining" {
			eaten.Mul(eaten, remainder)
		}
		if eaten.Sign() == 0 || eaten.Cmp(remainder) > 0 {
			return Meal{}, ErrInsufficientPreparedBatch
		}
		absolute, err := checkedPreparedFraction(eaten)
		if err != nil {
			return Meal{}, err
		}
		remainder.Sub(remainder, eaten)
		stored, err := checkedPreparedFraction(remainder)
		if err != nil {
			return Meal{}, err
		}
		if err := checkPreparedPortionDenominators(ctx, tx, account, batchID, absolute.Denominator); err != nil {
			return Meal{}, err
		}
		if err := updatePreparedRemainder(ctx, tx, account, batchID, stored); err != nil {
			return Meal{}, err
		}

		grams := preparedPortionGrams(batch.YieldGrams, eaten)
		protein, err := preparedPortionProtein(ctx, tx, account, batchID, eaten)
		if err != nil {
			return Meal{}, err
		}
		return readMeal(tx.QueryRow(ctx, `INSERT INTO meals
			(account_id, name, event_date, grams, prepared_batch_id, prepared_fraction_numerator,
			 prepared_fraction_denominator, prepared_protein_mg)
			VALUES ($1, $2, $3::text::date, $4, $5, $6, $7, $8) RETURNING `+mealColumns,
			account, batch.Name, input.Date, grams, batchID, absolute.Numerator, absolute.Denominator, protein))
	})
	if err != nil {
		return Meal{}, err
	}
	return meal, nil
}

func checkPreparedPortionDenominators(ctx context.Context, tx pgx.Tx, account, batchID string, newDenominator int64) error {
	rows, err := tx.Query(ctx, `SELECT prepared_fraction_denominator FROM meals
		WHERE account_id=$1 AND prepared_batch_id=$2 AND deleted_at IS NULL`, account, batchID)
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
