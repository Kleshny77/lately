package nutrition

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	ErrInvalidProductComposition  = errors.New("invalid product composition")
	ErrProductCompositionNotFound = errors.New("product composition not found")
)

type ProductCompositionInput struct {
	SourceURL string
	Nutrients []ProductNutrientInput
}

type ProductComposition struct {
	ID         string
	ProductID  string
	SourceURL  string
	RecordedAt time.Time
	Nutrients  []ProductNutrient
}

func (s *Store) RecordProductComposition(ctx context.Context, account, productID string, input ProductCompositionInput) (ProductComposition, error) {
	if !validProductComposition(input) {
		return ProductComposition{}, ErrInvalidProductComposition
	}
	var productUUID pgtype.UUID
	if err := productUUID.Scan(productID); err != nil {
		return ProductComposition{}, ErrProductNotFound
	}
	var composition ProductComposition
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var err error
		composition, err = saveProductComposition(ctx, tx, account, productUUID, input)
		if err != nil {
			return err
		}
		return requeueNutrientSearch(ctx, tx, account, composition.ProductID)
	})
	if err != nil {
		return ProductComposition{}, err
	}
	return composition, nil
}

func saveProductComposition(ctx context.Context, tx pgx.Tx, account string, productUUID pgtype.UUID, input ProductCompositionInput) (ProductComposition, error) {
	var composition ProductComposition
	var versionID pgtype.UUID
	err := tx.QueryRow(ctx, `INSERT INTO food_product_composition_versions (account_id, product_id, source_url)
		SELECT account_id, id, $3 FROM food_products WHERE account_id=$1 AND id=$2
		RETURNING id, product_id::text, source_url, recorded_at`, account, productUUID, input.SourceURL).
		Scan(&versionID, &composition.ProductID, &composition.SourceURL, &composition.RecordedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProductComposition{}, ErrProductNotFound
	}
	if err != nil {
		return ProductComposition{}, err
	}
	composition.ID = versionID.String()
	composition.Nutrients = make([]ProductNutrient, 0, len(input.Nutrients))
	// The header and its observations must become visible together.
	for _, entry := range input.Nutrients {
		entry.SourceURL = composition.SourceURL
		nutrient, err := insertProductNutrient(ctx, tx.QueryRow, account, productUUID, versionID, entry)
		if err != nil {
			return ProductComposition{}, err
		}
		composition.Nutrients = append(composition.Nutrients, nutrient)
	}
	composition.RecordedAt = composition.RecordedAt.UTC()
	slices.SortFunc(composition.Nutrients, func(a, b ProductNutrient) int {
		return strings.Compare(a.NutrientCode, b.NutrientCode)
	})
	return composition, nil
}

func (s *Store) ProductComposition(ctx context.Context, account, productID, versionID string) (ProductComposition, error) {
	var productUUID, versionUUID pgtype.UUID
	if productUUID.Scan(productID) != nil || versionUUID.Scan(versionID) != nil {
		return ProductComposition{}, ErrProductCompositionNotFound
	}
	var composition ProductComposition
	err := s.db.QueryRow(ctx, `SELECT id::text, product_id::text, source_url, recorded_at
		FROM food_product_composition_versions WHERE account_id=$1 AND product_id=$2 AND id=$3`,
		account, productUUID, versionUUID).
		Scan(&composition.ID, &composition.ProductID, &composition.SourceURL, &composition.RecordedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProductComposition{}, ErrProductCompositionNotFound
	}
	if err != nil {
		return ProductComposition{}, err
	}
	rows, err := s.db.Query(ctx, `SELECT `+productNutrientColumns+`, $4::text, nutrient.recorded_at
		FROM food_product_nutrients AS nutrient
		WHERE nutrient.account_id=$1 AND nutrient.product_id=$2 AND nutrient.composition_version_id=$3
		ORDER BY nutrient.nutrient_code COLLATE "C"`, account, productUUID, versionUUID, composition.SourceURL)
	if err != nil {
		return ProductComposition{}, err
	}
	composition.Nutrients, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ProductNutrient, error) {
		return readProductNutrient(row)
	})
	if err != nil {
		return ProductComposition{}, err
	}
	composition.RecordedAt = composition.RecordedAt.UTC()
	return composition, nil
}

func mealCompositionProtein(ctx context.Context, tx pgx.Tx, account string, versionID pgtype.UUID) (*int, error) {
	const basisMilliGrams = 100_000
	var amountMilli *int64
	var unit string
	// The version can be valid even when it contains no usable point value for protein.
	err := tx.QueryRow(ctx, `SELECT nutrient.amount_milli, COALESCE(nutrient.unit, '')
		FROM food_product_composition_versions AS version
		LEFT JOIN food_product_nutrients AS nutrient
			ON (nutrient.account_id, nutrient.product_id, nutrient.composition_version_id) = (version.account_id, version.product_id, version.id)
			AND nutrient.nutrient_code='protein' AND nutrient.basis_unit='g' AND nutrient.basis_milli=$3
			AND nutrient.unit IN ('g', 'mg')
		WHERE version.account_id=$1 AND version.id=$2`, account, versionID, basisMilliGrams).
		Scan(&amountMilli, &unit)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrProductCompositionNotFound
	}
	if err != nil || amountMilli == nil {
		return nil, err
	}
	var denominator int64 = 1
	if unit == "mg" {
		denominator = 1000
	}
	// Check the physical limit before rounding or adding to the input amount.
	if *amountMilli > basisMilliGrams*denominator {
		return nil, nil
	}
	protein := int((*amountMilli + denominator/2) / denominator)
	return &protein, nil
}

func validProductComposition(input ProductCompositionInput) bool {
	if len(input.Nutrients) == 0 || !validProductNutrientSource(input.SourceURL) {
		return false
	}
	seen := make(map[string]struct{}, len(input.Nutrients))
	for _, entry := range input.Nutrients {
		if (entry.SourceURL != "" && entry.SourceURL != input.SourceURL) || !validProductNutrientValue(entry) {
			return false
		}
		if _, duplicate := seen[entry.NutrientCode]; duplicate {
			return false
		}
		seen[entry.NutrientCode] = struct{}{}
	}
	return true
}
