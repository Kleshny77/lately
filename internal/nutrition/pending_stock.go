package nutrition

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrStockDebitNotPending            = errors.New("stock debit was not deferred")
	ErrStockDebitAlreadyCompleted      = errors.New("stock debit completed with different parameters")
	ErrStockTimingConfirmationRequired = errors.New("confirm when the stock was consumed relative to the physical count")
)

const stockTimingUnknown = "timing_unknown"

type StockDebitState struct {
	Status string      `json:"status"`
	Reason string      `json:"reason,omitempty"`
	Debit  *StockDebit `json:"debit,omitempty"`
}

func validPendingStockReason(reason string) bool {
	return reason == "lot_unknown" || reason == "unit_unknown"
}

type mealStockDebit struct {
	reason string
	debit  StockDebit
}

func (record mealStockDebit) state() StockDebitState {
	switch {
	case record.debit.LotID != "":
		return StockDebitState{Status: "completed", Debit: &record.debit}
	case record.reason != "":
		return StockDebitState{Status: "pending", Reason: record.reason}
	default:
		return StockDebitState{Status: "not_requested"}
	}
}

const mealStockDebitQuery = `SELECT COALESCE(p.reason, ''), COALESCE(d.lot_id::text, ''),
	COALESCE(d.quantity_milli, 0), COALESCE(l.quantity_unit, '')
	FROM meals m
	LEFT JOIN meal_pending_stock_debits p ON (p.account_id, p.meal_id) = (m.account_id, m.id)
	LEFT JOIN meal_stock_debits d ON (d.account_id, d.meal_id) = (m.account_id, m.id) AND d.restored_at IS NULL
	LEFT JOIN inventory_lots l ON (l.account_id, l.id) = (d.account_id, d.lot_id)
	WHERE m.account_id = $1 AND m.id = $2 AND m.deleted_at IS NULL`

func readMealStockDebit(row pgx.Row) (mealStockDebit, error) {
	var record mealStockDebit
	err := row.Scan(&record.reason, &record.debit.LotID, &record.debit.QuantityMilli, &record.debit.QuantityUnit)
	if errors.Is(err, pgx.ErrNoRows) {
		return mealStockDebit{}, ErrNotFound
	}
	return record, err
}

func (s *Store) MealStockDebit(ctx context.Context, account, mealID string) (StockDebitState, error) {
	record, err := readMealStockDebit(s.db.QueryRow(ctx, mealStockDebitQuery, account, mealID))
	if err != nil {
		return StockDebitState{}, err
	}
	return record.state(), nil
}

func (s *Store) CompleteStockDebit(ctx context.Context, account, mealID string, debit StockDebit) (StockDebitState, error) {
	return s.completeStockDebit(ctx, account, mealID, debit, false)
}

func (s *Store) CompleteStockMealDebit(ctx context.Context, account, mealID string, debit StockDebit) (StockDebitState, error) {
	return s.completeStockDebit(ctx, account, mealID, debit, true)
}

func (s *Store) completeStockDebit(ctx context.Context, account, mealID string, debit StockDebit, checkLotProduct bool) (StockDebitState, error) {
	if err := debit.validate(""); err != nil {
		return StockDebitState{}, err
	}
	var result StockDebitState
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, account); err != nil {
			return err
		}
		record, err := readMealStockDebit(tx.QueryRow(ctx, mealStockDebitQuery, account, mealID))
		if err != nil {
			return err
		}
		switch {
		case record.reason == stockTimingUnknown:
			return ErrStockTimingConfirmationRequired
		case record.reason == "":
			return ErrStockDebitNotPending
		case record.debit.LotID == "":
			var at *time.Time
			if err := tx.QueryRow(ctx, `SELECT (to_jsonb(m)->>'consumed_at')::timestamptz FROM meals m
				WHERE account_id=$1 AND id=$2`, account, mealID).Scan(&at); err != nil {
				return err
			}
			if at == nil {
				if err := recordStockDebit(ctx, tx, account, mealID, debit, checkLotProduct); err != nil {
					return err
				}
			} else {
				lot, err := readMealTimeLot(ctx, tx, account, debit.LotID)
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrStockLotNotFound
				}
				if err != nil {
					return err
				}
				if lot.purchased.After(*at) {
					return InvalidStockInput{Field: "stock_debit.consumed_at"}
				}
				if checkLotProduct {
					if err := checkStockMealProduct(ctx, tx, account, mealID, debit.LotID); err != nil {
						return err
					}
				}
				var countID *string
				var position string
				count, err := readStockCount(tx.QueryRow(ctx, latestStockCountQuery, account, stockCountNameKey(lot.evidence.lotName), lot.unit))
				switch {
				case errors.Is(err, ErrStockCountNotFound):
				case err != nil:
					return err
				case !count.CountedAt.Before(lot.purchased):
					countID, position = &count.ID, "before"
					if at.After(count.CountedAt) {
						position = "after"
					}
				}
				if err := recordTimedStockDebit(ctx, tx, account, mealID, debit, *at, *at, countID, position); err != nil {
					return err
				}
			}
			record.debit = debit
		case record.debit != debit:
			return ErrStockDebitAlreadyCompleted
		}
		result = record.state()
		return nil
	})
	if err != nil {
		return StockDebitState{}, err
	}
	return result, nil
}
