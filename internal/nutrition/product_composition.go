package nutrition

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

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
	return s.confirmProductComposition(ctx, account, productID, nil, input)
}

func (s *Store) ConfirmProductComposition(ctx context.Context, account, productID, operation string, input ProductCompositionInput) (ProductComposition, error) {
	if utf8.RuneCountInString(input.SourceURL) > maxProteinSourceURLLength {
		return ProductComposition{}, ErrInvalidProductComposition
	}
	return s.confirmProductComposition(ctx, account, productID, &operation, input)
}

func (s *Store) confirmProductComposition(ctx context.Context, account, productID string, operation *string, input ProductCompositionInput) (ProductComposition, error) {
	if !validProductComposition(input) {
		return ProductComposition{}, ErrInvalidProductComposition
	}
	var productUUID pgtype.UUID
	if err := productUUID.Scan(productID); err != nil || !productUUID.Valid {
		return ProductComposition{}, ErrProductNotFound
	}
	var fingerprint [sha256.Size]byte
	if operation != nil {
		var err error
		fingerprint, err = compositionFingerprint(productUUID.String(), input)
		if err != nil {
			return ProductComposition{}, err
		}
	}

	var composition ProductComposition
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, account); errors.Is(err, pgx.ErrNoRows) {
			return ErrProductNotFound
		} else if err != nil {
			return err
		}
		if operation != nil {
			var previousFingerprint []byte
			var versionID pgtype.UUID
			err := tx.QueryRow(ctx, `SELECT fingerprint, composition_version_id FROM product_composition_confirmations
				WHERE account_id=$1 AND operation_id=$2`, account, *operation).Scan(&previousFingerprint, &versionID)
			if err == nil {
				if !bytes.Equal(previousFingerprint, fingerprint[:]) {
					return ErrOperationReuse
				}
				composition, err = readProductComposition(ctx, tx, account, productUUID, versionID)
				return err
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if _, err := lockNutrientSearchProduct(ctx, tx, account, productUUID.String()); err != nil {
			return err
		}
		var err error
		composition, err = saveProductComposition(ctx, tx, account, productUUID, input)
		if err != nil {
			return err
		}
		if err := confirmPendingMealProtein(ctx, tx, account, composition); err != nil {
			return err
		}
		if err := requeueNutrientSearch(ctx, tx, account, composition.ProductID); err != nil {
			return err
		}
		if operation != nil {
			_, err = tx.Exec(ctx, `INSERT INTO product_composition_confirmations
				(account_id, operation_id, fingerprint, product_id, composition_version_id)
				VALUES ($1,$2,$3,$4,$5)`, account, *operation, fingerprint[:], productUUID, composition.ID)
		}
		return err
	})
	if err != nil {
		return ProductComposition{}, err
	}
	return composition, nil
}

func compositionFingerprint(productID string, input ProductCompositionInput) ([sha256.Size]byte, error) {
	input.Nutrients = slices.Clone(input.Nutrients)
	for index := range input.Nutrients {
		input.Nutrients[index].SourceURL = ""
	}
	slices.SortFunc(input.Nutrients, func(a, b ProductNutrientInput) int {
		return strings.Compare(a.NutrientCode, b.NutrientCode)
	})
	encoded, err := json.Marshal(input)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(append([]byte(productID+"\n"), encoded...)), nil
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
		if entry.SourceURL == "" {
			entry.SourceURL = composition.SourceURL
		}
		nutrient, err := insertProductNutrient(ctx, tx.QueryRow, account, productUUID, versionID, composition.SourceURL, entry)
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
	return readProductComposition(ctx, s.db, account, productUUID, versionUUID)
}

func readProductComposition(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, account string, productUUID, versionUUID pgtype.UUID) (ProductComposition, error) {
	var composition ProductComposition
	err := db.QueryRow(ctx, `SELECT id::text, product_id::text, source_url, recorded_at
		FROM food_product_composition_versions WHERE account_id=$1 AND product_id=$2 AND id=$3`,
		account, productUUID, versionUUID).
		Scan(&composition.ID, &composition.ProductID, &composition.SourceURL, &composition.RecordedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProductComposition{}, ErrProductCompositionNotFound
	}
	if err != nil {
		return ProductComposition{}, err
	}
	rows, err := db.Query(ctx, `SELECT `+productNutrientColumns+`, COALESCE(nutrient.source_url, $4::text), nutrient.recorded_at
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
	id := versionID.String()
	lot, err := pinnedLot(ctx, tx, account, &id)
	if err != nil {
		return nil, err
	}
	if lot != nil {
		return nil, ErrProductCompositionNotFound
	}
	density, _, err := readCompositionProtein(ctx, tx, account, versionID)
	return density, err
}

// MealConfirmedProteinSource reads provenance for a meal already loaded from this account.
func (s *Store) MealConfirmedProteinSource(ctx context.Context, account string, meal Meal) (string, error) {
	if meal.CompositionVersionID == nil || meal.ProteinMgPer100g == nil || meal.ProteinEstimate != nil {
		return "", nil
	}
	var versionID pgtype.UUID
	if err := versionID.Scan(*meal.CompositionVersionID); err != nil {
		return "", nil
	}
	density, sourceURL, err := readCompositionProtein(ctx, s.db, account, versionID)
	if errors.Is(err, ErrProductCompositionNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if density == nil || *density != *meal.ProteinMgPer100g || !validProductNutrientSource(sourceURL) {
		return "", nil
	}
	return sourceURL, nil
}

func readCompositionProtein(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, account string, versionID pgtype.UUID) (*int, string, error) {
	var amountMilli *int64
	var unit, sourceURL string
	// The version can be valid even when it contains no usable point value for protein.
	err := db.QueryRow(ctx, `SELECT nutrient.amount_milli, COALESCE(nutrient.unit, ''), COALESCE(nutrient.source_url, version.source_url)
		FROM food_product_composition_versions AS version
		LEFT JOIN food_product_nutrients AS nutrient
			ON (nutrient.account_id, nutrient.product_id, nutrient.composition_version_id) = (version.account_id, version.product_id, version.id)
			AND nutrient.nutrient_code='protein' AND nutrient.basis_unit='g' AND nutrient.basis_milli=$3
			AND nutrient.unit IN ('g', 'mg')
		WHERE version.account_id=$1 AND version.id=$2`, account, versionID, proteinBasisMilliGrams).
		Scan(&amountMilli, &unit, &sourceURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", ErrProductCompositionNotFound
	}
	if err != nil {
		return nil, "", err
	}
	return pointProteinPer100g(amountMilli, unit, proteinBasisMilliGrams, "g"), sourceURL, nil
}

func pointProteinPer100g(amount *int64, unit string, basis int64, basisUnit string) *int {
	milliMilligrams, valid := pointProteinMilliMgPer100g(amount, unit, basis, basisUnit)
	if !valid {
		return nil
	}
	return new(int((milliMilligrams + 500) / 1000))
}

func pointProteinMilliMgPer100g(amount *int64, unit string, basis int64, basisUnit string) (int64, bool) {
	if amount == nil || *amount < 0 || basis != proteinBasisMilliGrams || basisUnit != "g" {
		return 0, false
	}
	switch unit {
	case "g":
		if *amount <= proteinBasisMilliGrams {
			return *amount * 1000, true
		}
	case "mg":
		if *amount <= proteinBasisMilliGrams*1000 {
			return *amount, true
		}
	}
	return 0, false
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
