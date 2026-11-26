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
	name := strings.TrimSpace(input.Name)
	if !validProductName(name) {
		return Product{}, ErrInvalidProduct
	}
	if input.Identity == nil {
		// Creating a name-only card also works before the identity columns exist.
		var product Product
		err := s.db.QueryRow(ctx, `INSERT INTO food_products (account_id, name)
			VALUES ($1, $2) RETURNING id::text, name`, account, name).Scan(&product.ID, &product.Name)
		return product, err
	}
	identity, err := normalizeProductIdentity(input.Identity)
	if err != nil {
		return Product{}, err
	}
	product, err := readProduct(s.db.QueryRow(ctx, `INSERT INTO food_products (account_id, name, identity, variant_key)
		VALUES ($1, $2, $3, $4) RETURNING id::text, name, identity`, account, name, identity, variantKey(identity.Variant)))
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

func matchReceiptProduct(ctx context.Context, tx pgx.Tx, account string, identity *ProductIdentity) (*string, error) {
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
		if provided, saved := variantKey(identity.Variant), variantKey(product.Identity.Variant); provided != nil && saved != nil && *provided != *saved {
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
