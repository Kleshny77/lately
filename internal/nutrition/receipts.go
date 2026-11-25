package nutrition

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const (
	maxReceiptItems      = 100
	maxReceiptNameLength = 160
)

var (
	ErrReceiptNotFound       = errors.New("receipt not found")
	fiscalReceiptCodePattern = regexp.MustCompile(`^[0-9]{1,20}$`)
)

type InvalidReceipt struct{ Field string }

func (InvalidReceipt) Error() string { return "invalid receipt" }

type ReceiptConflict struct{ ReceiptID string }

func (ReceiptConflict) Error() string { return "receipt payload has changed" }

type FiscalReceiptIdentity struct {
	FN string `json:"fn"`
	FD string `json:"fd"`
	FP string `json:"fp"`
}

type ReceiptItem struct {
	Name             string `json:"name"`
	QuantityMilli    int64  `json:"quantity_milli"`
	QuantityUnit     string `json:"quantity_unit"`
	LineTotalKopecks *int64 `json:"line_total_kopecks"`
}

type CreateReceipt struct {
	FiscalIdentity FiscalReceiptIdentity `json:"fiscal_identity"`
	PurchasedAt    time.Time             `json:"purchased_at"`
	StoreName      string                `json:"store_name,omitempty"`
	Items          []ReceiptItem         `json:"items"`
}

type Receipt struct {
	ID string `json:"id"`
	CreateReceipt
}

func normalizeReceipt(input CreateReceipt) (CreateReceipt, error) {
	key := input.FiscalIdentity
	if !fiscalReceiptCodePattern.MatchString(key.FN) || !fiscalReceiptCodePattern.MatchString(key.FD) ||
		!fiscalReceiptCodePattern.MatchString(key.FP) {
		return CreateReceipt{}, InvalidReceipt{Field: "fiscal_identity"}
	}
	// Match the timestamp precision and time zone used when reading back from PostgreSQL.
	input.PurchasedAt = input.PurchasedAt.UTC().Truncate(time.Microsecond)
	if input.PurchasedAt.IsZero() || input.PurchasedAt.Year() < 1 || input.PurchasedAt.Year() > 9999 {
		return CreateReceipt{}, InvalidReceipt{Field: "purchased_at"}
	}
	input.StoreName = strings.TrimSpace(input.StoreName)
	if !validReceiptName(input.StoreName) {
		return CreateReceipt{}, InvalidReceipt{Field: "store_name"}
	}
	if len(input.Items) == 0 || len(input.Items) > maxReceiptItems {
		return CreateReceipt{}, InvalidReceipt{Field: "items"}
	}
	input.Items = slices.Clone(input.Items)
	for i := range input.Items {
		item := &input.Items[i]
		item.Name = strings.TrimSpace(item.Name)
		switch {
		case item.Name == "" || !validReceiptName(item.Name):
			return CreateReceipt{}, InvalidReceipt{Field: "name"}
		case item.QuantityMilli < 1:
			return CreateReceipt{}, InvalidReceipt{Field: "quantity_milli"}
		case item.QuantityUnit != "piece" && item.QuantityUnit != "g" && item.QuantityUnit != "ml":
			return CreateReceipt{}, InvalidReceipt{Field: "quantity_unit"}
		case item.LineTotalKopecks != nil && *item.LineTotalKopecks < 0:
			return CreateReceipt{}, InvalidReceipt{Field: "line_total_kopecks"}
		}
	}
	return input, nil
}

func validReceiptName(name string) bool {
	return utf8.ValidString(name) && utf8.RuneCountInString(name) <= maxReceiptNameLength && !strings.ContainsRune(name, 0)
}

const receiptColumns = `id::text, fn, fd, fp, purchased_at, store_name`

func (s *Store) CreateReceipt(ctx context.Context, account string, input CreateReceipt) (Receipt, bool, error) {
	input, err := normalizeReceipt(input)
	if err != nil {
		return Receipt{}, false, err
	}
	key := input.FiscalIdentity
	var receipt Receipt
	created := false
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO food_receipts (account_id, fn, fd, fp, purchased_at, store_name)
			VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (account_id, fn, fd, fp) DO NOTHING RETURNING id::text`,
			account, key.FN, key.FD, key.FP, input.PurchasedAt, input.StoreName).Scan(&receipt.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			// The unique key waits for a concurrent writer. A new statement sees its committed header and items.
			row := tx.QueryRow(ctx, `SELECT `+receiptColumns+` FROM food_receipts
				WHERE account_id=$1 AND fn=$2 AND fd=$3 AND fp=$4`, account, key.FN, key.FD, key.FP)
			receipt, err = readReceipt(ctx, tx.Query, account, row)
			if err != nil {
				return err
			}
			if !sameReceipt(input, receipt.CreateReceipt) {
				return ReceiptConflict{ReceiptID: receipt.ID}
			}
			return nil
		}
		if err != nil {
			return err
		}
		for i, item := range input.Items {
			_, err := tx.Exec(ctx, `INSERT INTO food_receipt_items
				(account_id, receipt_id, position, name, quantity_milli, quantity_unit, line_total_kopecks)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				account, receipt.ID, i+1, item.Name, item.QuantityMilli, item.QuantityUnit, item.LineTotalKopecks)
			if err != nil {
				return err
			}
		}
		receipt.CreateReceipt = input
		created = true
		return nil
	})
	if err != nil {
		return Receipt{}, false, err
	}
	return receipt, created, nil
}

func (s *Store) Receipt(ctx context.Context, account, id string) (Receipt, error) {
	row := s.db.QueryRow(ctx, `SELECT `+receiptColumns+` FROM food_receipts WHERE account_id=$1 AND id=$2`, account, id)
	return readReceipt(ctx, s.db.Query, account, row)
}

func readReceipt(ctx context.Context, query func(context.Context, string, ...any) (pgx.Rows, error), account string, row pgx.Row) (Receipt, error) {
	var receipt Receipt
	key := &receipt.FiscalIdentity
	err := row.Scan(&receipt.ID, &key.FN, &key.FD, &key.FP, &receipt.PurchasedAt, &receipt.StoreName)
	if errors.Is(err, pgx.ErrNoRows) {
		return Receipt{}, ErrReceiptNotFound
	}
	if err != nil {
		return Receipt{}, err
	}
	receipt.PurchasedAt = receipt.PurchasedAt.UTC()
	rows, err := query(ctx, `SELECT name, quantity_milli, quantity_unit, line_total_kopecks
		FROM food_receipt_items WHERE account_id=$1 AND receipt_id=$2 ORDER BY position`, account, receipt.ID)
	if err != nil {
		return Receipt{}, err
	}
	receipt.Items, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ReceiptItem, error) {
		var item ReceiptItem
		err := row.Scan(&item.Name, &item.QuantityMilli, &item.QuantityUnit, &item.LineTotalKopecks)
		return item, err
	})
	return receipt, err
}

func sameReceipt(a, b CreateReceipt) bool {
	return a.PurchasedAt.Equal(b.PurchasedAt) && a.StoreName == b.StoreName &&
		slices.EqualFunc(a.Items, b.Items, func(a, b ReceiptItem) bool {
			if a.Name != b.Name || a.QuantityMilli != b.QuantityMilli || a.QuantityUnit != b.QuantityUnit {
				return false
			}
			if a.LineTotalKopecks == nil || b.LineTotalKopecks == nil {
				return a.LineTotalKopecks == b.LineTotalKopecks
			}
			return *a.LineTotalKopecks == *b.LineTotalKopecks
		})
}
