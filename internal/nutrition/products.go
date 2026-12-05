package nutrition

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const maxProductNameLength = 160

var (
	ErrInvalidProductIdentity = errors.New("invalid product identity")
	ErrProductGTINConflict    = errors.New("product with this GTIN already exists")
)

type ProductVariant struct {
	Brand                string `json:"brand"`
	Name                 string `json:"name"`
	PackageQuantityMilli int64  `json:"package_quantity_milli"`
	PackageUnit          string `json:"package_unit"`
}

type ProductIdentity struct {
	GTIN    string          `json:"gtin,omitempty"`
	Variant *ProductVariant `json:"variant,omitempty"`
}

type CreateProduct struct {
	Name     string           `json:"name"`
	Identity *ProductIdentity `json:"identity,omitempty"`
}

type Product struct {
	ID string `json:"id"`
	CreateProduct
}

func (s *Store) CreateProduct(ctx context.Context, account, name string) (Product, error) {
	return s.CreateProductCard(ctx, account, CreateProduct{Name: name})
}

func (s *Store) CreateProductCard(ctx context.Context, account string, input CreateProduct) (Product, error) {
	input, err := normalizeProductCard(input)
	if err != nil {
		return Product{}, err
	}
	if input.Identity == nil {
		return saveProductCard(ctx, s.db.QueryRow, account, input)
	}
	var product Product
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// Manual purchases check for a competing identity before creating a card.
		if err := lockAccountWrites(ctx, tx, account); err != nil {
			return err
		}
		var err error
		product, err = saveProductCard(ctx, tx.QueryRow, account, input)
		return err
	})
	if err != nil {
		return Product{}, err
	}
	return product, nil
}

func normalizeProductCard(input CreateProduct) (CreateProduct, error) {
	input.Name = strings.TrimSpace(input.Name)
	if !validProductName(input.Name) {
		return CreateProduct{}, ErrInvalidProduct
	}
	identity, err := normalizeProductIdentity(input.Identity)
	if err != nil {
		return CreateProduct{}, err
	}
	input.Identity = identity
	return input, nil
}

func saveProductCard(ctx context.Context, queryRow func(context.Context, string, ...any) pgx.Row, account string, input CreateProduct) (Product, error) {
	if input.Identity == nil {
		// Creating a name-only card also works before the identity columns exist.
		var product Product
		err := queryRow(ctx, `INSERT INTO food_products (account_id, name)
			VALUES ($1, $2) RETURNING id::text, name`, account, input.Name).Scan(&product.ID, &product.Name)
		return product, err
	}
	product, err := readProduct(queryRow(ctx, `INSERT INTO food_products (account_id, name, identity, variant_key)
		VALUES ($1, $2, $3, $4) RETURNING id::text, name, identity`, account, input.Name, input.Identity, variantKey(input.Identity.Variant)))
	var dbError *pgconn.PgError
	if errors.As(err, &dbError) && dbError.ConstraintName == "food_products_account_gtin_idx" {
		return Product{}, ErrProductGTINConflict
	}
	return product, err
}

func (s *Store) Product(ctx context.Context, account, id string) (Product, error) {
	return readProduct(s.db.QueryRow(ctx, `SELECT id::text, name, identity FROM food_products WHERE account_id=$1 AND id=$2`, account, id))
}

func readProduct(row pgx.Row) (Product, error) {
	var product Product
	err := row.Scan(&product.ID, &product.Name, &product.Identity)
	if errors.Is(err, pgx.ErrNoRows) {
		return Product{}, ErrProductNotFound
	}
	return product, err
}

func normalizeProductIdentity(input *ProductIdentity) (*ProductIdentity, error) {
	if input == nil {
		return nil, nil
	}
	identity := *input
	if identity.GTIN == "" && identity.Variant == nil {
		return nil, ErrInvalidProductIdentity
	}
	if identity.GTIN != "" {
		code, valid := CanonicalProductGTIN(identity.GTIN)
		if !valid {
			return nil, ErrInvalidProductIdentity
		}
		identity.GTIN = code
	}
	if identity.Variant != nil {
		variant := *identity.Variant
		variant.Brand = strings.TrimSpace(variant.Brand)
		variant.Name = strings.TrimSpace(variant.Name)
		if !validProductName(variant.Brand) || !validProductName(variant.Name) ||
			variant.PackageQuantityMilli <= 0 || !validProductUnit(variant.PackageUnit) {
			return nil, ErrInvalidProductIdentity
		}
		identity.Variant = &variant
	}
	return &identity, nil
}

func validProductName(name string) bool {
	return name != "" && utf8.ValidString(name) && !strings.ContainsRune(name, 0) && utf8.RuneCountInString(name) <= maxProductNameLength
}

func validProductUnit(unit string) bool {
	return unit == "g" || unit == "ml" || unit == "piece"
}

const canonicalGTINLength = 14

// CanonicalProductGTIN checks the digit count and checksum and pads a valid GTIN to 14 digits.
func CanonicalProductGTIN(code string) (string, bool) {
	switch len(code) {
	case 8, 12, 13, canonicalGTINLength:
	default:
		return "", false
	}
	// The rightmost digit is the check digit. The preceding digits alternate weights 3 and 1.
	sum, weight := 0, 1
	for i := len(code) - 1; i >= 0; i-- {
		digit := code[i]
		if digit < '0' || digit > '9' {
			return "", false
		}
		sum += int(digit-'0') * weight
		weight = 4 - weight
	}
	if sum%10 != 0 {
		return "", false
	}
	return strings.Repeat("0", canonicalGTINLength-len(code)) + code, true
}

func variantKey(variant *ProductVariant) *ProductVariant {
	if variant == nil {
		return nil
	}
	key := *variant
	// Fold text in Go so matching is independent of the database's locale.
	key.Brand = strings.ToLower(key.Brand)
	key.Name = strings.ToLower(key.Name)
	return &key
}

func matchReceiptProduct(ctx context.Context, tx pgx.Tx, account string, item ReceiptItem) (*string, error) {
	identity := item.Identity
	if identity == nil {
		return nil, nil
	}
	if identity.GTIN != "" {
		product, err := readProduct(tx.QueryRow(ctx, `SELECT id::text, name, identity FROM food_products
			WHERE account_id=$1 AND identity->>'gtin'=$2`, account, identity.GTIN))
		if errors.Is(err, ErrProductNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		savedVariant := product.Identity.Variant
		if savedVariant == nil && (identity.Variant != nil || item.QuantityUnit != "piece") {
			observed, consistent, err := knownPackageReadingVariant(ctx, tx, account, product.ID, identity.GTIN)
			if err != nil {
				return nil, err
			}
			// A weighed line can identify a bulk product by barcode. Once a label
			// identifies a package, total weight alone cannot establish that package.
			if !consistent || identity.Variant == nil && observed != nil {
				return nil, nil
			}
			savedVariant = observed
		}
		if identity.Variant != nil && (savedVariant == nil || *variantKey(identity.Variant) != *variantKey(savedVariant)) {
			return nil, nil
		}
		return &product.ID, nil
	}

	var id *string
	err := tx.QueryRow(ctx, `SELECT CASE WHEN count(*) = 1 THEN min(id::text) END
		FROM (SELECT id FROM food_products WHERE account_id=$1 AND variant_key=$2 LIMIT 2) AS candidates`,
		account, variantKey(identity.Variant)).Scan(&id)
	return id, err
}
