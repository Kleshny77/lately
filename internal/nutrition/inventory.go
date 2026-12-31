package nutrition

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrReceiptItemNotFound    = errors.New("receipt item not found")
	ErrReceiptInFuture        = errors.New("receipt purchase date is in the future")
	ErrStockLotNotFound       = errors.New("stock lot not found")
	ErrStockUnitMismatch      = errors.New("stock debit unit differs from lot unit")
	ErrStockProductMismatch   = errors.New("stock lot is not linked to the known product of the meal")
	ErrInsufficientStock      = errors.New("stock lot has insufficient quantity")
	ErrInventoryWriteRequired = errors.New("inventory write permission is required for linked portion correction")
)

type InvalidStockInput struct{ Field string }

func (InvalidStockInput) Error() string { return "invalid stock input" }

type ReceiveStockLot struct {
	ReceiptID    string `json:"receipt_id"`
	ItemPosition int    `json:"item_position"`
}

type StockLot struct {
	ID                     string               `json:"id"`
	ReceiptID              string               `json:"receipt_id,omitempty"`
	ItemPosition           int                  `json:"item_position,omitempty"`
	ReceivedQuantityMilli  int64                `json:"received_quantity_milli"`
	RemainingQuantityMilli int64                `json:"remaining_quantity_milli"`
	QuantityUnit           string               `json:"quantity_unit"`
	ReceivedAt             time.Time            `json:"received_at"`
	ManualPurchase         *ManualStockPurchase `json:"manual_purchase,omitempty"`
	BundleParentLotID      *string              `json:"bundle_parent_lot_id,omitempty"`
	BundleComponent        *StockLotComponent   `json:"bundle_component,omitempty"`
	FinishedAt             *time.Time           `json:"finished_at,omitempty"`
	ExpiresOn              *string              `json:"expires_on,omitempty"`
}

type StockLotComponent struct {
	ProductID string `json:"product_id"`
	Name      string `json:"name"`
}

type StockDebit struct {
	LotID         string `json:"lot_id"`
	QuantityMilli int64  `json:"quantity_milli"`
	QuantityUnit  string `json:"quantity_unit"`
}

func (debit StockDebit) validate(fieldPrefix string) error {
	if debit.QuantityMilli < 1 {
		return InvalidStockInput{Field: fieldPrefix + "quantity_milli"}
	}
	if !validProductUnit(debit.QuantityUnit) {
		return InvalidStockInput{Field: fieldPrefix + "quantity_unit"}
	}
	return nil
}

const stockLotBaseColumns = `id::text, COALESCE(receipt_id::text, ''), COALESCE(item_position, 0),
	received_quantity_milli, remaining_quantity_milli, quantity_unit, received_at`
const stockLotColumns = stockLotBaseColumns + `, manual_product_id::text, manual_name, manual_purchased_at, expires_on, bundle_parent_lot_id::text, finished_at`

func readStockLot(row pgx.Row) (StockLot, error) {
	var lot StockLot
	var manualProductID, manualName *string
	var manualPurchasedAt, expiresOn *time.Time
	err := row.Scan(&lot.ID, &lot.ReceiptID, &lot.ItemPosition, &lot.ReceivedQuantityMilli,
		&lot.RemainingQuantityMilli, &lot.QuantityUnit, &lot.ReceivedAt, &manualProductID, &manualName, &manualPurchasedAt, &expiresOn, &lot.BundleParentLotID, &lot.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return StockLot{}, ErrStockLotNotFound
	}
	if err != nil {
		return StockLot{}, err
	}
	lot.ReceivedAt = lot.ReceivedAt.UTC()
	if lot.BundleParentLotID != nil {
		lot.BundleComponent = &StockLotComponent{ProductID: *manualProductID, Name: *manualName}
	} else if manualProductID != nil {
		lot.ManualPurchase = &ManualStockPurchase{ProductID: *manualProductID, Name: *manualName, PurchasedAt: manualPurchasedAt.UTC()}
	}
	if lot.FinishedAt != nil {
		lot.FinishedAt = new(lot.FinishedAt.UTC())
	}
	if expiresOn != nil {
		lot.ExpiresOn = new(expiresOn.Format(time.DateOnly))
	}
	return lot, nil
}

func (s *Store) StockLot(ctx context.Context, account, id string) (StockLot, error) {
	return readStockLot(s.db.QueryRow(ctx, `SELECT `+stockLotColumns+` FROM inventory_lots
		WHERE account_id = $1 AND id = $2`, account, id))
}

func (s *Store) ReceiveStockLot(ctx context.Context, account string, input ReceiveStockLot) (StockLot, bool, error) {
	if input.ItemPosition < 1 || input.ItemPosition > maxReceiptItems {
		return StockLot{}, false, InvalidStockInput{Field: "item_position"}
	}
	var lot StockLot
	created := false
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var err error
		lot, created, err = saveStockLot(ctx, tx, account, input, stockLotColumns)
		if err != nil || !created {
			return err
		}
		return enqueueReceiptNutrientSearches(ctx, tx, account, input.ReceiptID, &input.ItemPosition)
	})
	if err != nil {
		return StockLot{}, false, err
	}
	return lot, created, nil
}

func saveStockLot(ctx context.Context, tx pgx.Tx, account string, input ReceiveStockLot, columns string) (StockLot, bool, error) {
	row := tx.QueryRow(ctx, `INSERT INTO inventory_lots
		(account_id, receipt_id, item_position, received_quantity_milli, remaining_quantity_milli, quantity_unit)
		SELECT i.account_id, i.receipt_id, i.position, i.quantity_milli, i.quantity_milli, i.quantity_unit
		FROM food_receipt_items i
		JOIN food_receipts r ON (r.account_id, r.id) = (i.account_id, i.receipt_id)
		WHERE i.account_id = $1 AND i.receipt_id = $2 AND i.position = $3
		  AND r.purchased_at <= transaction_timestamp()
		ON CONFLICT (account_id, receipt_id, item_position) DO NOTHING RETURNING `+columns,
		account, input.ReceiptID, input.ItemPosition)
	lot, err := readStockLot(row)
	if err == nil {
		return lot, true, nil
	}
	if !errors.Is(err, ErrStockLotNotFound) {
		return StockLot{}, false, err
	}

	// A conflict can wait on a concurrent insert. The next statement sees
	// the committed lot, including any depletion since it was received.
	lot, err = readStockLot(tx.QueryRow(ctx, `SELECT `+columns+` FROM inventory_lots
		WHERE account_id = $1 AND receipt_id = $2 AND item_position = $3`,
		account, input.ReceiptID, input.ItemPosition))
	if !errors.Is(err, ErrStockLotNotFound) {
		return lot, false, err
	}

	var future bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM food_receipt_items i
		JOIN food_receipts r ON (r.account_id, r.id) = (i.account_id, i.receipt_id)
		WHERE i.account_id = $1 AND i.receipt_id = $2 AND i.position = $3
		  AND r.purchased_at > transaction_timestamp()
	)`, account, input.ReceiptID, input.ItemPosition).Scan(&future)
	if err != nil {
		return StockLot{}, false, err
	}
	if future {
		return StockLot{}, false, ErrReceiptInFuture
	}
	return StockLot{}, false, ErrReceiptItemNotFound
}

func recordStockDebit(ctx context.Context, tx pgx.Tx, account, mealID string, debit StockDebit, checkLotProduct bool) error {
	if checkLotProduct {
		if err := checkStockMealProduct(ctx, tx, account, mealID, debit.LotID); err != nil {
			return err
		}
	}
	if err := checkMealSourceLot(ctx, tx, account, mealID, debit.LotID); err != nil {
		return err
	}
	if _, err := debitStockLotForFood(ctx, tx, account, debit); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO meal_stock_debits (account_id, meal_id, lot_id, quantity_milli)
		VALUES ($1, $2, $3, $4)`, account, mealID, debit.LotID, debit.QuantityMilli)
	return err
}

func recordCreatedStockDebitTiming(ctx context.Context, tx pgx.Tx, account, mealID, lotID string, consumedAt time.Time) error {
	var lotName, unit string
	var purchasedAt, now time.Time
	err := tx.QueryRow(ctx, `SELECT COALESCE(i.name, l.manual_name), l.quantity_unit, `+stockLotPurchaseTime+`, clock_timestamp()
		`+stockLotEvidenceSources+`
		WHERE l.account_id=$1 AND l.id=$2`, account, lotID).Scan(&lotName, &unit, &purchasedAt, &now)
	if err != nil {
		return err
	}
	// The eating time can be known while its attribution to this physical lot
	// remains uncertain. Keep the existing conservative debit in that case.
	if consumedAt.Before(purchasedAt) || consumedAt.After(now) {
		return nil
	}
	countID, position, err := exactStockCountAnchor(ctx, tx, account, lotName, unit, purchasedAt, consumedAt)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE meal_stock_debits
		SET spent_not_before=$3, spent_not_after=$3, time_count_id=$4, count_position=NULLIF($5, '')
		WHERE account_id=$1 AND meal_id=$2 AND restored_at IS NULL`,
		account, mealID, consumedAt, countID, position)
	return err
}

func setStockDebitFollowsPortion(ctx context.Context, tx pgx.Tx, account, mealID string, follows bool) error {
	_, err := tx.Exec(ctx, `UPDATE meal_stock_debits SET follows_portion=$3
		WHERE account_id=$1 AND meal_id=$2 AND restored_at IS NULL`, account, mealID, follows)
	return err
}

// A direct gram-for-gram debit follows a corrected meal portion. All other
// debits keep their explicitly recorded quantity.
func correctLinkedStockPortion(ctx context.Context, tx pgx.Tx, account, mealID string, grams int, canInventoryWrite bool) error {
	var lotID string
	var quantity int64
	err := tx.QueryRow(ctx, `SELECT d.lot_id::text, d.quantity_milli
		FROM meal_stock_debits d
		JOIN inventory_lots l ON (l.account_id, l.id) = (d.account_id, d.lot_id)
		WHERE d.account_id=$1 AND d.meal_id=$2 AND d.restored_at IS NULL AND d.follows_portion
		AND l.finished_at IS NULL AND l.quantity_unit='g'`, account, mealID).Scan(&lotID, &quantity)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	corrected := int64(grams) * 1000
	delta := corrected - quantity
	if delta != 0 && !canInventoryWrite {
		return ErrInventoryWriteRequired
	}
	switch {
	case delta > 0:
		if _, err := debitStockLotForFood(ctx, tx, account, StockDebit{LotID: lotID, QuantityMilli: delta, QuantityUnit: "g"}); err != nil {
			return err
		}
	case delta < 0:
		if err := restoreLotQuantity(ctx, tx, account, lotID, -delta); err != nil {
			return err
		}
	default:
		return nil
	}
	_, err = tx.Exec(ctx, `UPDATE meal_stock_debits SET quantity_milli=$3
		WHERE account_id=$1 AND meal_id=$2 AND restored_at IS NULL`, account, mealID, corrected)
	return err
}

func checkStockMealProduct(ctx context.Context, tx pgx.Tx, account, mealID, lotID string) error {
	var mealProduct, lotProduct *string
	err := tx.QueryRow(ctx, `SELECT COALESCE(m.product_id, v.product_id)::text,
		COALESCE(l.manual_product_id, i.product_id)::text
		FROM meals m
		JOIN inventory_lots l ON l.account_id = m.account_id AND l.id = $3
		LEFT JOIN food_product_composition_versions v ON (v.account_id, v.id) = (m.account_id, m.composition_version_id)
		LEFT JOIN food_receipt_items i ON (i.account_id, i.receipt_id, i.position) = (l.account_id, l.receipt_id, l.item_position)
		WHERE m.account_id = $1 AND m.id = $2`, account, mealID, lotID).Scan(&mealProduct, &lotProduct)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStockLotNotFound
	}
	if err != nil {
		return err
	}
	if mealProduct != nil && (lotProduct == nil || *mealProduct != *lotProduct) {
		return ErrStockProductMismatch
	}
	return nil
}

func debitStockLotForFood(ctx context.Context, tx pgx.Tx, account string, debit StockDebit) (int64, error) {
	if err := checkReceiptPackageForDebit(ctx, tx, account, debit.LotID); err != nil {
		return 0, err
	}
	return debitStockLot(ctx, tx, account, debit)
}

func debitStockLot(ctx context.Context, tx pgx.Tx, account string, debit StockDebit) (int64, error) {
	var remaining int64
	err := tx.QueryRow(ctx, `UPDATE inventory_lots SET remaining_quantity_milli = remaining_quantity_milli - $3
		WHERE account_id = $1 AND id = $2 AND remaining_quantity_milli >= $3 AND quantity_unit = $4
		RETURNING remaining_quantity_milli`, account, debit.LotID, debit.QuantityMilli, debit.QuantityUnit).Scan(&remaining)
	if !errors.Is(err, pgx.ErrNoRows) {
		return remaining, err
	}

	var unit string
	err = tx.QueryRow(ctx, `SELECT quantity_unit FROM inventory_lots WHERE account_id = $1 AND id = $2`,
		account, debit.LotID).Scan(&unit)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, ErrStockLotNotFound
	case err != nil:
		return 0, err
	case unit != debit.QuantityUnit:
		return 0, ErrStockUnitMismatch
	default:
		return 0, ErrInsufficientStock
	}
}

func restoreStockDebit(ctx context.Context, tx pgx.Tx, account, mealID string) error {
	var lotID string
	var quantity int64
	err := tx.QueryRow(ctx, `UPDATE meal_stock_debits SET restored_at = statement_timestamp()
		WHERE account_id = $1 AND meal_id = $2 AND restored_at IS NULL RETURNING lot_id::text, quantity_milli`,
		account, mealID).Scan(&lotID, &quantity)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return restoreLotQuantity(ctx, tx, account, lotID, quantity)
}

func restoreLotQuantity(ctx context.Context, tx pgx.Tx, account, lotID string, quantity int64) error {
	// The subtraction in the guard keeps the subsequent addition within the
	// original received quantity, even if that quantity is the bigint maximum.
	tag, err := tx.Exec(ctx, `UPDATE inventory_lots SET remaining_quantity_milli = CASE
		WHEN finished_at IS NULL THEN remaining_quantity_milli + $3 ELSE remaining_quantity_milli END
		WHERE account_id = $1 AND id = $2 AND (finished_at IS NOT NULL OR remaining_quantity_milli <= received_quantity_milli - $3)`,
		account, lotID, quantity)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("stock restoration would exceed received quantity")
	}
	return nil
}
