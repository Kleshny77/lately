package nutrition

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

type AdjustStockLot struct {
	QuantityMilli int64  `json:"quantity_milli"`
	QuantityUnit  string `json:"quantity_unit"`
}

type StockLotAdjustment struct {
	LotID                  string    `json:"lot_id"`
	QuantityMilli          int64     `json:"quantity_milli"`
	QuantityUnit           string    `json:"quantity_unit"`
	AdjustedAt             time.Time `json:"adjusted_at"`
	RemainingQuantityMilli int64     `json:"remaining_quantity_milli"`
}

const adjustmentColumns = `lot_id::text, quantity_milli, quantity_unit, adjusted_at, remaining_quantity_milli`

func readStockAdjustment(row pgx.Row) (StockLotAdjustment, error) {
	var adjustment StockLotAdjustment
	err := row.Scan(&adjustment.LotID, &adjustment.QuantityMilli, &adjustment.QuantityUnit,
		&adjustment.AdjustedAt, &adjustment.RemainingQuantityMilli)
	adjustment.AdjustedAt = adjustment.AdjustedAt.UTC()
	return adjustment, err
}

func (s *Store) AdjustStockLot(ctx context.Context, account, operation, lotID string, input AdjustStockLot) (StockLotAdjustment, bool, error) {
	debit := StockDebit{LotID: lotID, QuantityMilli: input.QuantityMilli, QuantityUnit: input.QuantityUnit}
	if err := debit.validate(""); err != nil {
		return StockLotAdjustment{}, false, err
	}
	var adjustment StockLotAdjustment
	created := false
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, account); err != nil {
			return err
		}
		var err error
		adjustment, err = readStockAdjustment(tx.QueryRow(ctx, `SELECT `+adjustmentColumns+` FROM inventory_lot_adjustments
			WHERE account_id = $1 AND operation_id = $2`, account, operation))
		if err == nil {
			if adjustment.LotID != lotID || adjustment.QuantityMilli != input.QuantityMilli || adjustment.QuantityUnit != input.QuantityUnit {
				return ErrOperationReuse
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		remaining, err := debitStockLot(ctx, tx, account, debit)
		if err != nil {
			return err
		}
		adjustment, err = readStockAdjustment(tx.QueryRow(ctx, `INSERT INTO inventory_lot_adjustments
			(account_id, operation_id, lot_id, quantity_milli, quantity_unit, remaining_quantity_milli)
			VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+adjustmentColumns,
			account, operation, lotID, input.QuantityMilli, input.QuantityUnit, remaining))
		created = err == nil
		return err
	})
	if err != nil {
		return StockLotAdjustment{}, false, err
	}
	return adjustment, created, nil
}
