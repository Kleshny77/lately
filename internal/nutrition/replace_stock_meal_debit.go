package nutrition

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

type StockDebitReplacementNeedsTiming struct {
	Count             StockCount
	RequiresExactTime bool
}

func (StockDebitReplacementNeedsTiming) Error() string {
	return ErrStockTimingConfirmationRequired.Error()
}

func (StockDebitReplacementNeedsTiming) Unwrap() error { return ErrStockTimingConfirmationRequired }

type previousStockDebit struct {
	lotID          string
	lotName        string
	receivedAt     time.Time
	unit           string
	first, last    *time.Time
	countedAt      *time.Time
	countPosition  string
	followsPortion bool
}

func readPreviousStockDebit(ctx context.Context, tx pgx.Tx, account, mealID string) (previousStockDebit, error) {
	var previous previousStockDebit
	err := tx.QueryRow(ctx, `SELECT d.lot_id::text, COALESCE(i.name, l.manual_name), l.received_at,
		l.quantity_unit, d.spent_not_before, d.spent_not_after, c.counted_at, COALESCE(d.count_position, ''), d.follows_portion
		FROM meal_stock_debits d
		JOIN inventory_lots l ON (l.account_id, l.id) = (d.account_id, d.lot_id)
		LEFT JOIN food_receipt_items i ON (i.account_id, i.receipt_id, i.position) = (l.account_id, l.receipt_id, l.item_position)
		LEFT JOIN inventory_counts c ON (c.account_id, c.id) = (d.account_id, d.time_count_id)
		WHERE d.account_id = $1 AND d.meal_id = $2 AND d.restored_at IS NULL`, account, mealID).Scan(
		&previous.lotID, &previous.lotName, &previous.receivedAt, &previous.unit, &previous.first,
		&previous.last, &previous.countedAt, &previous.countPosition, &previous.followsPortion)
	if errors.Is(err, pgx.ErrNoRows) {
		return previousStockDebit{}, InvalidStockInput{Field: "stock_debit.replace_existing"}
	}
	return previous, err
}

func replaceMealStockDebit(ctx context.Context, tx pgx.Tx, account string, meal Meal, input RefineStockMeal) (StockDebitState, string, error) {
	previous, err := readPreviousStockDebit(ctx, tx, account, meal.ID)
	if err != nil {
		return StockDebitState{}, "", err
	}
	debit := *input.StockDebit
	if debit.LotID == previous.lotID {
		return StockDebitState{}, "", InvalidStockInput{Field: "stock_debit.lot_id"}
	}
	lot, err := readRefinementLot(ctx, tx, account, input.ProductID, debit.LotID)
	if err != nil {
		return StockDebitState{}, "", err
	}
	if lot.unit != debit.QuantityUnit {
		return StockDebitState{}, "", ErrStockUnitMismatch
	}
	if lot.remaining < debit.QuantityMilli {
		return StockDebitState{}, "", ErrInsufficientStock
	}
	first, last, err := replacementConsumptionBounds(ctx, tx, account, lot, meal, input, previous)
	if err != nil {
		return StockDebitState{}, "", err
	}
	question, err := affectedStockCount(ctx, tx, account, lot)
	if err != nil {
		return StockDebitState{}, "", err
	}
	var countID *string
	var position string
	if question != nil {
		count := question.count
		switch {
		case first.After(count.CountedAt):
			position = "after"
		case !last.After(count.CountedAt):
			position = "before"
		default:
			return StockDebitState{}, "", StockDebitReplacementNeedsTiming{Count: count, RequiresExactTime: question.requiresExactTime}
		}
		if !question.requiresExactTime {
			countID = &count.ID
		} else {
			position = ""
		}
	}

	if err := preservePreviousCount(ctx, tx, account, meal.ID, previous); err != nil {
		return StockDebitState{}, "", err
	}
	if err := restoreStockDebit(ctx, tx, account, meal.ID); err != nil {
		return StockDebitState{}, "", err
	}
	if err := recordTimedStockDebit(ctx, tx, account, meal.ID, debit, first, last, countID, position); err != nil {
		return StockDebitState{}, "", err
	}
	return StockDebitState{Status: "completed", Debit: &debit}, lot.evidence.product.Name, nil
}

func replacementConsumptionBounds(ctx context.Context, tx pgx.Tx, account string, lot refinementLot, meal Meal, input RefineStockMeal, previous previousStockDebit) (time.Time, time.Time, error) {
	first, last, err := stockConsumptionBounds(ctx, tx, account, lot, input)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	switch input.CountPosition {
	case "before":
		last = last.Add(-time.Microsecond)
	case "after":
		first = first.Add(time.Microsecond)
	}
	// The stored meal time is authoritative. The purchase bounds from the wrong
	// lot do not establish when the right lot was consumed.
	exact := meal.ConsumedAt
	if exact == nil {
		exact = previous.exactTime()
	}
	if exact != nil {
		first, last = laterTime(first, *exact), earlierTime(last, *exact)
	} else {
		switch previous.countPosition {
		case "before":
			last = earlierTime(last, earlierTime(*previous.last, previous.countedAt.Add(-time.Microsecond)))
		case "after":
			first = laterTime(first, laterTime(*previous.first, previous.countedAt.Add(time.Microsecond)))
			last = earlierTime(last, *previous.last)
		}
	}
	if first.After(last) {
		field := "stock_debit.consumed_at"
		if input.CountID != nil {
			field = "stock_debit.position"
		}
		return time.Time{}, time.Time{}, InvalidStockInput{Field: field}
	}
	return first, last, nil
}

func (previous previousStockDebit) exactTime() *time.Time {
	if previous.first != nil && previous.first.Equal(*previous.last) {
		return previous.first
	}
	return nil
}

func laterTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func earlierTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// A later count may already cover a lot that was registered late, even if the
// original debit predated that count and had no explicit anchor.
func preservePreviousCount(ctx context.Context, tx pgx.Tx, account, mealID string, previous previousStockDebit) error {
	if previous.countedAt != nil || previous.last == nil {
		return nil
	}
	count, err := readStockCount(tx.QueryRow(ctx, latestStockCountQuery, account, stockCountNameKey(previous.lotName), previous.unit))
	switch {
	case errors.Is(err, ErrStockCountNotFound):
		return nil
	case err != nil:
		return err
	case previous.last.After(count.CountedAt) || !previous.receivedAt.After(count.CountedAt):
		return nil
	}
	_, err = tx.Exec(ctx, `UPDATE meal_stock_debits SET time_count_id = $3, count_position = 'before'
		WHERE account_id = $1 AND meal_id = $2 AND restored_at IS NULL`, account, mealID, count.ID)
	return err
}
