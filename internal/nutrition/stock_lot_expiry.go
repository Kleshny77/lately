package nutrition

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var ErrStockLotExpiryConflict = errors.New("stock lot expiry changed")

func (s *Store) inventoryDay(at time.Time) string {
	return at.In(s.stockLocation).Format(time.DateOnly)
}

type SetStockLotExpiry struct {
	ExpiresOn         *string `json:"expires_on"`
	ExpectedExpiresOn *string `json:"expected_expires_on"`
}

func parseStockLotExpiry(value *string, field string) (*time.Time, error) {
	if value == nil {
		return nil, nil
	}
	date, err := time.Parse(time.DateOnly, *value)
	if err != nil || date.Year() < 1 || date.Format(time.DateOnly) != *value {
		return nil, InvalidStockInput{Field: field}
	}
	return &date, nil
}

func (s *Store) SetStockLotExpiry(ctx context.Context, account, lotID string, input SetStockLotExpiry) (StockLot, error) {
	id, valid := canonicalUUID(lotID)
	if !valid {
		return StockLot{}, ErrStockLotNotFound
	}
	desired, err := parseStockLotExpiry(input.ExpiresOn, "expires_on")
	if err != nil {
		return StockLot{}, err
	}
	if _, err := parseStockLotExpiry(input.ExpectedExpiresOn, "expected_expires_on"); err != nil {
		return StockLot{}, err
	}
	var lot StockLot
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var err error
		lot, err = readStockLot(tx.QueryRow(ctx, `SELECT `+stockLotColumns+` FROM inventory_lots
			WHERE account_id = $1 AND id = $2 FOR UPDATE`, account, id))
		if err != nil || sameExpiryDate(lot.ExpiresOn, input.ExpiresOn) {
			return err
		}
		if !sameExpiryDate(lot.ExpiresOn, input.ExpectedExpiresOn) {
			return ErrStockLotExpiryConflict
		}
		lot, err = readStockLot(tx.QueryRow(ctx, `UPDATE inventory_lots SET expires_on = $3
			WHERE account_id = $1 AND id = $2 RETURNING `+stockLotColumns, account, id, desired))
		return err
	})
	if err != nil {
		return StockLot{}, err
	}
	return lot, nil
}

func sameExpiryDate(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
