package nutrition

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrManualProductUnresolved = errors.New("manual purchase product is unresolved")
	ErrManualPurchaseInFuture  = errors.New("manual purchase date is in the future")
)

const maxManualQuantityMilli = 9_007_199_254_740_991

type CreateManualStockLot struct {
	ProductID     string         `json:"product_id,omitempty"`
	Product       *CreateProduct `json:"product,omitempty"`
	PurchasedAt   time.Time      `json:"purchased_at"`
	QuantityMilli int64          `json:"quantity_milli"`
	QuantityUnit  string         `json:"quantity_unit"`
}

type ManualStockPurchase struct {
	ProductID   string    `json:"product_id"`
	Name        string    `json:"name"`
	PurchasedAt time.Time `json:"purchased_at"`
}

func normalizeManualStockLot(input CreateManualStockLot) (CreateManualStockLot, error) {
	switch {
	case (input.ProductID == "") == (input.Product == nil):
		return CreateManualStockLot{}, InvalidStockInput{Field: "product"}
	case input.PurchasedAt.IsZero() || input.PurchasedAt.UTC().Year() < 1 || input.PurchasedAt.UTC().Year() > 9999:
		return CreateManualStockLot{}, InvalidStockInput{Field: "purchased_at"}
	case input.QuantityMilli <= 0 || input.QuantityMilli > maxManualQuantityMilli:
		return CreateManualStockLot{}, InvalidStockInput{Field: "quantity_milli"}
	case !validProductUnit(input.QuantityUnit):
		return CreateManualStockLot{}, InvalidStockInput{Field: "quantity_unit"}
	}
	input.PurchasedAt = input.PurchasedAt.UTC().Truncate(time.Microsecond)
	if input.ProductID != "" {
		id, valid := canonicalUUID(input.ProductID)
		if !valid {
			return CreateManualStockLot{}, InvalidStockInput{Field: "product_id"}
		}
		input.ProductID = id
		return input, nil
	}
	product, err := normalizeProductCard(*input.Product)
	switch {
	case errors.Is(err, ErrInvalidProduct):
		return CreateManualStockLot{}, InvalidStockInput{Field: "product"}
	case err != nil || product.Identity == nil:
		return CreateManualStockLot{}, ErrManualProductUnresolved
	case product.Identity.Variant != nil && product.Identity.Variant.PackageQuantityMilli > maxManualQuantityMilli:
		return CreateManualStockLot{}, InvalidStockInput{Field: "product"}
	}
	input.Product = &product
	return input, nil
}

func manualPurchaseFingerprint(input CreateManualStockLot) ([sha256.Size]byte, error) {
	if input.Product != nil {
		product := *input.Product
		identity := *product.Identity
		identity.Variant = variantKey(identity.Variant)
		product.Identity = &identity
		input.Product = &product
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

func resolveManualStockProduct(ctx context.Context, tx pgx.Tx, account string, input CreateManualStockLot) (Product, error) {
	if input.ProductID != "" {
		return readProduct(tx.QueryRow(ctx, `SELECT id::text, name, identity FROM food_products
			WHERE account_id=$1 AND id=$2`, account, input.ProductID))
	}

	identity := input.Product.Identity
	variant := variantKey(identity.Variant)
	if identity.GTIN != "" {
		product, err := readProduct(tx.QueryRow(ctx, `SELECT id::text, name, identity FROM food_products
			WHERE account_id=$1 AND identity->>'gtin'=$2`, account, identity.GTIN))
		if err == nil {
			recorded := variantKey(product.Identity.Variant)
			if recorded != nil && variant != nil && *recorded != *variant {
				return Product{}, ErrManualProductUnresolved
			}
			return product, nil
		}
		if !errors.Is(err, ErrProductNotFound) {
			return Product{}, err
		}
	}
	if variant == nil {
		return Product{}, ErrManualProductUnresolved
	}

	rows, err := tx.Query(ctx, `SELECT id::text, name, identity FROM food_products
		WHERE account_id=$1 AND variant_key=$2 ORDER BY id LIMIT 2`, account, variant)
	if err != nil {
		return Product{}, err
	}
	matches, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Product, error) { return readProduct(row) })
	if err != nil {
		return Product{}, err
	}
	switch {
	case len(matches) > 1 || (len(matches) != 0 && identity.GTIN != ""):
		return Product{}, ErrManualProductUnresolved
	case len(matches) == 1:
		return matches[0], nil
	default:
		product, err := saveProductCard(ctx, tx.QueryRow, account, *input.Product)
		if errors.Is(err, ErrProductGTINConflict) {
			return Product{}, ErrManualProductUnresolved
		}
		return product, err
	}
}

func (s *Store) ReceiveManualStockLot(ctx context.Context, account, operation string, input CreateManualStockLot) (StockLot, bool, error) {
	requestedTime := input.PurchasedAt.UTC()
	input, err := normalizeManualStockLot(input)
	if err != nil {
		return StockLot{}, false, err
	}
	fingerprint, err := manualPurchaseFingerprint(input)
	if err != nil {
		return StockLot{}, false, err
	}
	var lot StockLot
	created := false
	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, account); err != nil {
			return err
		}
		var id string
		var storedFingerprint []byte
		err := tx.QueryRow(ctx, `SELECT id::text, manual_fingerprint FROM inventory_lots
			WHERE account_id=$1 AND manual_operation_id=$2`, account, operation).Scan(&id, &storedFingerprint)
		if err == nil {
			if !bytes.Equal(storedFingerprint, fingerprint[:]) {
				return ErrOperationReuse
			}
			lot, err = readStockLot(tx.QueryRow(ctx, `SELECT `+stockLotColumns+` FROM inventory_lots
				WHERE account_id=$1 AND id=$2`, account, id))
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		var now time.Time
		if err := tx.QueryRow(ctx, "SELECT statement_timestamp()").Scan(&now); err != nil {
			return err
		}
		if requestedTime.After(now) {
			return ErrManualPurchaseInFuture
		}
		product, err := resolveManualStockProduct(ctx, tx, account, input)
		if err != nil {
			return err
		}
		if _, err := lockNutrientSearchProduct(ctx, tx, account, product.ID); err != nil {
			return err
		}

		lot, err = readStockLot(tx.QueryRow(ctx, `INSERT INTO inventory_lots
			(account_id, manual_product_id, manual_name, manual_purchased_at, manual_operation_id, manual_fingerprint,
			 received_quantity_milli, remaining_quantity_milli, quantity_unit)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$7,$8) RETURNING `+stockLotColumns,
			account, product.ID, product.Name, input.PurchasedAt, operation, fingerprint[:], input.QuantityMilli, input.QuantityUnit))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO product_nutrient_searches (account_id, product_id)
			VALUES ($1,$2) ON CONFLICT (account_id, product_id) DO NOTHING`, account, product.ID)
		created = err == nil
		return err
	})
	if err != nil {
		return StockLot{}, false, err
	}
	return lot, created, nil
}
