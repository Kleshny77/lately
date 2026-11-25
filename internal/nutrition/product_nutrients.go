package nutrition

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	ErrProductNotFound         = errors.New("product not found")
	ErrProductNutrientNotFound = errors.New("product nutrient not found")
	ErrInvalidProduct          = errors.New("invalid product")
	ErrInvalidProductNutrient  = errors.New("invalid product nutrient")
)

const maxProductNameLength = 160

var nutrientCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

type Product struct {
	ID   string
	Name string
}

type ProductNutrientRange struct {
	MinMilli int64
	MaxMilli int64
}

// ProductNutrientInput expresses quantities in thousandths of their units.
// Set AmountMilli for a point value or Range for an interval. If both are nil,
// the source does not provide a value. A present zero is a known value.
type ProductNutrientInput struct {
	NutrientCode string
	AmountMilli  *int64
	Range        *ProductNutrientRange
	Unit         string
	BasisMilli   int64
	BasisUnit    string
	SourceURL    string
}

type ProductNutrient struct {
	ID         string
	ProductID  string
	RecordedAt time.Time
	ProductNutrientInput
}

func (s *Store) CreateProduct(ctx context.Context, account, name string) (Product, error) {
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || strings.ContainsRune(name, 0) || utf8.RuneCountInString(name) > maxProductNameLength {
		return Product{}, ErrInvalidProduct
	}
	var product Product
	err := s.db.QueryRow(ctx, `INSERT INTO food_products (account_id, name)
		VALUES ($1, $2) RETURNING id::text, name`, account, name).Scan(&product.ID, &product.Name)
	return product, err
}

const productNutrientColumns = `id::text, product_id::text, nutrient_code, amount_milli, min_milli, max_milli, unit,
	basis_milli, basis_unit, source_url, recorded_at`

func (s *Store) RecordProductNutrient(ctx context.Context, account, productID string, input ProductNutrientInput) (ProductNutrient, error) {
	if !validProductNutrient(input) {
		return ProductNutrient{}, ErrInvalidProductNutrient
	}
	var productUUID pgtype.UUID
	if err := productUUID.Scan(productID); err != nil {
		return ProductNutrient{}, ErrProductNotFound
	}
	var minMilli, maxMilli *int64
	if bounds := input.Range; bounds != nil {
		minMilli, maxMilli = &bounds.MinMilli, &bounds.MaxMilli
	}
	// Derive the owner and product from the same row so a different account
	// cannot attach a record to this product.
	nutrient, err := readProductNutrient(s.db.QueryRow(ctx, `INSERT INTO food_product_nutrients
		(account_id, product_id, nutrient_code, amount_milli, min_milli, max_milli, unit, basis_milli, basis_unit, source_url)
		SELECT account_id, id, $3, $4, $5, $6, $7, $8, $9, $10
		FROM food_products WHERE account_id=$1 AND id=$2
		RETURNING `+productNutrientColumns, account, productUUID, input.NutrientCode, input.AmountMilli, minMilli, maxMilli,
		input.Unit, input.BasisMilli, input.BasisUnit, input.SourceURL))
	if errors.Is(err, pgx.ErrNoRows) {
		return ProductNutrient{}, ErrProductNotFound
	}
	return nutrient, err
}

func (s *Store) ProductNutrient(ctx context.Context, account, productID, id string) (ProductNutrient, error) {
	var productUUID, nutrientUUID pgtype.UUID
	if productUUID.Scan(productID) != nil || nutrientUUID.Scan(id) != nil {
		return ProductNutrient{}, ErrProductNutrientNotFound
	}
	nutrient, err := readProductNutrient(s.db.QueryRow(ctx, `SELECT `+productNutrientColumns+`
		FROM food_product_nutrients WHERE account_id=$1 AND product_id=$2 AND id=$3`, account, productUUID, nutrientUUID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ProductNutrient{}, ErrProductNutrientNotFound
	}
	return nutrient, err
}

func readProductNutrient(row pgx.Row) (ProductNutrient, error) {
	var nutrient ProductNutrient
	var minMilli, maxMilli *int64
	err := row.Scan(&nutrient.ID, &nutrient.ProductID, &nutrient.NutrientCode, &nutrient.AmountMilli, &minMilli, &maxMilli,
		&nutrient.Unit, &nutrient.BasisMilli, &nutrient.BasisUnit, &nutrient.SourceURL, &nutrient.RecordedAt)
	if err != nil {
		return ProductNutrient{}, err
	}
	if minMilli != nil && maxMilli != nil {
		nutrient.Range = &ProductNutrientRange{MinMilli: *minMilli, MaxMilli: *maxMilli}
	}
	nutrient.RecordedAt = nutrient.RecordedAt.UTC()
	return nutrient, nil
}

func validProductNutrient(input ProductNutrientInput) bool {
	if !nutrientCodePattern.MatchString(input.NutrientCode) || input.BasisMilli <= 0 ||
		(input.AmountMilli != nil && *input.AmountMilli < 0) {
		return false
	}
	if bounds := input.Range; bounds != nil &&
		(input.AmountMilli != nil || bounds.MinMilli < 0 || bounds.MaxMilli < bounds.MinMilli) {
		return false
	}
	switch input.Unit {
	case "g", "mg", "ug", "kcal", "kj":
	default:
		return false
	}
	switch input.BasisUnit {
	case "g", "ml", "piece", "serving":
	default:
		return false
	}
	if !utf8.ValidString(input.SourceURL) || strings.IndexFunc(input.SourceURL, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return false
	}
	source, err := url.Parse(input.SourceURL)
	return err == nil && (source.Scheme == "http" || source.Scheme == "https") && source.Hostname() != "" && source.User == nil
}
