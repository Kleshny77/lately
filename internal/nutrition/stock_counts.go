package nutrition

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
)

var (
	ErrStockCountNotFound = errors.New("stock count not found")
	ErrStockCountConflict = errors.New("stock count already exists with a different quantity")
)

type CreateStockCount struct {
	Name          string    `json:"name"`
	QuantityMilli *int64    `json:"quantity_milli"`
	QuantityUnit  string    `json:"quantity_unit"`
	CountedAt     time.Time `json:"counted_at"`
}

type StockCount struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	QuantityMilli int64     `json:"quantity_milli"`
	QuantityUnit  string    `json:"quantity_unit"`
	CountedAt     time.Time `json:"counted_at"`
}

func stockCountName(raw string) (name, key string, err error) {
	name = strings.TrimSpace(raw)
	if !validProductName(name) {
		return "", "", InvalidStockInput{Field: "name"}
	}
	return name, stockCountNameKey(name), nil
}

func stockCountNameKey(name string) string {
	return strings.Map(foldStockCountRune, strings.Join(strings.Fields(name), " "))
}

func foldStockCountRune(original rune) rune {
	// Each Unicode case pair or group maps to one representative without expanding letters.
	canonical := original
	for variant := unicode.SimpleFold(original); variant != original; variant = unicode.SimpleFold(variant) {
		canonical = min(canonical, variant)
	}
	return canonical
}

const stockCountColumns = `id::text, name, quantity_milli, quantity_unit, counted_at`

const latestStockCountQuery = `SELECT ` + stockCountColumns + ` FROM inventory_counts
	WHERE account_id = $1 AND name_key = $2 AND quantity_unit = $3
	ORDER BY counted_at DESC LIMIT 1`

func readStockCount(row pgx.Row) (StockCount, error) {
	var count StockCount
	err := row.Scan(&count.ID, &count.Name, &count.QuantityMilli, &count.QuantityUnit, &count.CountedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return StockCount{}, ErrStockCountNotFound
	}
	if err != nil {
		return StockCount{}, err
	}
	count.CountedAt = count.CountedAt.UTC()
	return count, nil
}

func (s *Store) CreateStockCount(ctx context.Context, account string, input CreateStockCount) (StockCount, bool, error) {
	name, key, err := stockCountName(input.Name)
	if err != nil {
		return StockCount{}, false, err
	}
	unit := input.QuantityUnit
	countedAt := input.CountedAt.UTC()
	switch {
	case input.QuantityMilli == nil || *input.QuantityMilli < 0:
		return StockCount{}, false, InvalidStockInput{Field: "quantity_milli"}
	case !validProductUnit(unit):
		return StockCount{}, false, InvalidStockInput{Field: "quantity_unit"}
	case countedAt.IsZero() || countedAt.Year() < 1 || countedAt.Year() > 9999 || countedAt.After(time.Now()):
		return StockCount{}, false, InvalidStockInput{Field: "counted_at"}
	}
	// Match PostgreSQL's precision before inserting or matching the observation key.
	countedAt = countedAt.Truncate(time.Microsecond)
	quantity := *input.QuantityMilli
	var count StockCount
	created := false
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, account); err != nil {
			return err
		}
		var err error
		count, err = readStockCount(tx.QueryRow(ctx, `INSERT INTO inventory_counts
			(account_id, name, name_key, quantity_milli, quantity_unit, counted_at)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (account_id, name_key, quantity_unit, counted_at) DO NOTHING RETURNING `+stockCountColumns,
			account, name, key, quantity, unit, countedAt))
		if err == nil {
			created = true
			return nil
		}
		if !errors.Is(err, ErrStockCountNotFound) {
			return err
		}

		// The insert may have waited for a concurrent writer. Read the committed first observation.
		count, err = readStockCount(tx.QueryRow(ctx, `SELECT `+stockCountColumns+` FROM inventory_counts
			WHERE account_id = $1 AND name_key = $2 AND quantity_unit = $3 AND counted_at = $4`,
			account, key, unit, countedAt))
		if err != nil {
			return err
		}
		if count.QuantityMilli != quantity {
			return ErrStockCountConflict
		}
		return nil
	})
	if err != nil {
		return StockCount{}, false, err
	}
	return count, created, nil
}

func (s *Store) LatestStockCount(ctx context.Context, account, rawName, unit string) (StockCount, error) {
	_, key, err := stockCountName(rawName)
	if err != nil {
		return StockCount{}, err
	}
	if !validProductUnit(unit) {
		return StockCount{}, InvalidStockInput{Field: "quantity_unit"}
	}
	return readStockCount(s.db.QueryRow(ctx, latestStockCountQuery, account, key, unit))
}

func (s *Store) StockCount(ctx context.Context, account, id string) (StockCount, error) {
	return readStockCount(s.db.QueryRow(ctx, `SELECT `+stockCountColumns+` FROM inventory_counts
		WHERE account_id = $1 AND id = $2`, account, id))
}
