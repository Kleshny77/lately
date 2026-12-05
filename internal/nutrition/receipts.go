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
	Name             string           `json:"name"`
	QuantityMilli    int64            `json:"quantity_milli"`
	QuantityUnit     string           `json:"quantity_unit"`
	LineTotalKopecks *int64           `json:"line_total_kopecks"`
	Identity         *ProductIdentity `json:"identity,omitempty"`
}

type SavedReceiptItem struct {
	ReceiptItem
	ProductID *string `json:"product_id,omitempty"`
}

type CreateReceipt struct {
	FiscalIdentity FiscalReceiptIdentity `json:"fiscal_identity"`
	PurchasedAt    time.Time             `json:"purchased_at"`
	StoreName      string                `json:"store_name,omitempty"`
	Items          []ReceiptItem         `json:"items"`
}

type Receipt struct {
	ID             string                `json:"id"`
	FiscalIdentity FiscalReceiptIdentity `json:"fiscal_identity"`
	PurchasedAt    time.Time             `json:"purchased_at"`
	StoreName      string                `json:"store_name,omitempty"`
	Items          []SavedReceiptItem    `json:"items"`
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
		case !validProductUnit(item.QuantityUnit):
			return CreateReceipt{}, InvalidReceipt{Field: "quantity_unit"}
		case item.LineTotalKopecks != nil && *item.LineTotalKopecks < 0:
			return CreateReceipt{}, InvalidReceipt{Field: "line_total_kopecks"}
		}
		identity, err := normalizeProductIdentity(item.Identity)
		if err != nil {
			return CreateReceipt{}, InvalidReceipt{Field: "identity"}
		}
		item.Identity = identity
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
	var receipt Receipt
	created := false
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if slices.ContainsFunc(input.Items, func(item ReceiptItem) bool {
			return item.Identity != nil && item.Identity.GTIN != "" && item.Identity.Variant != nil
		}) {
			// See either the accepted label or a pending receipt when the label queues reconciliation.
			if err := lockAccountWrites(ctx, tx, account); err != nil {
				return err
			}
		}
		var err error
		receipt, created, err = saveReceipt(ctx, tx, account, input)
		if err != nil || !created {
			return err
		}
		return enqueueReceiptNutrientSearches(ctx, tx, account, receipt.ID, nil)
	})
	if err != nil {
		return Receipt{}, false, err
	}
	return receipt, created, nil
}

func saveReceipt(ctx context.Context, tx pgx.Tx, account string, input CreateReceipt) (Receipt, bool, error) {
	key := input.FiscalIdentity
	var receipt Receipt
	err := tx.QueryRow(ctx, `INSERT INTO food_receipts (account_id, fn, fd, fp, purchased_at, store_name)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (account_id, fn, fd, fp) DO NOTHING RETURNING id::text`,
		account, key.FN, key.FD, key.FP, input.PurchasedAt, input.StoreName).Scan(&receipt.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		// The unique key waits for a concurrent writer. A new statement sees its committed header and items.
		row := tx.QueryRow(ctx, `SELECT `+receiptColumns+` FROM food_receipts
			WHERE account_id=$1 AND fn=$2 AND fd=$3 AND fp=$4`, account, key.FN, key.FD, key.FP)
		receipt, err = readReceipt(ctx, tx.Query, account, row)
		if err != nil {
			return Receipt{}, false, err
		}
		if !sameReceipt(input, receipt) {
			return Receipt{}, false, ReceiptConflict{ReceiptID: receipt.ID}
		}
		return receipt, false, nil
	}
	if err != nil {
		return Receipt{}, false, err
	}
	receipt.FiscalIdentity = input.FiscalIdentity
	receipt.PurchasedAt = input.PurchasedAt
	receipt.StoreName = input.StoreName
	receipt.Items = make([]SavedReceiptItem, 0, len(input.Items))
	for i, item := range input.Items {
		productID, err := matchReceiptProduct(ctx, tx, account, item)
		if err != nil {
			return Receipt{}, false, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO food_receipt_items
			(account_id, receipt_id, position, name, quantity_milli, quantity_unit, line_total_kopecks, identity, product_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			account, receipt.ID, i+1, item.Name, item.QuantityMilli, item.QuantityUnit, item.LineTotalKopecks, item.Identity, productID)
		if err != nil {
			return Receipt{}, false, err
		}
		receipt.Items = append(receipt.Items, SavedReceiptItem{ReceiptItem: item, ProductID: productID})
	}
	return receipt, true, nil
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
	rows, err := query(ctx, `SELECT name, quantity_milli, quantity_unit, line_total_kopecks, identity, product_id::text
		FROM food_receipt_items WHERE account_id=$1 AND receipt_id=$2 ORDER BY position`, account, receipt.ID)
	if err != nil {
		return Receipt{}, err
	}
	receipt.Items, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (SavedReceiptItem, error) {
		var item SavedReceiptItem
		err := row.Scan(&item.Name, &item.QuantityMilli, &item.QuantityUnit, &item.LineTotalKopecks, &item.Identity, &item.ProductID)
		return item, err
	})
	return receipt, err
}

func sameReceipt(a CreateReceipt, b Receipt) bool {
	return a.PurchasedAt.Equal(b.PurchasedAt) && a.StoreName == b.StoreName &&
		slices.EqualFunc(a.Items, b.Items, func(a ReceiptItem, b SavedReceiptItem) bool {
			if a.Name != b.Name || a.QuantityMilli != b.QuantityMilli || a.QuantityUnit != b.QuantityUnit {
				return false
			}
			if !sameProductIdentity(a.Identity, b.Identity) {
				return false
			}
			if a.LineTotalKopecks == nil || b.LineTotalKopecks == nil {
				return a.LineTotalKopecks == b.LineTotalKopecks
			}
			return *a.LineTotalKopecks == *b.LineTotalKopecks
		})
}

func sameProductIdentity(a, b *ProductIdentity) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.GTIN != b.GTIN {
		return false
	}
	if a.Variant == nil || b.Variant == nil {
		return a.Variant == b.Variant
	}
	return *a.Variant == *b.Variant
}
