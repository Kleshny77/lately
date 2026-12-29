package nutrition

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const maxProteinSourceURLLength = 2048

type ProteinEstimate struct {
	ProteinMgPer100g *int   `json:"protein_mg_per_100g"`
	SourceURL        string `json:"source_url"`
}

func validProteinEstimate(estimate *ProteinEstimate) bool {
	return estimate.ProteinMgPer100g != nil && *estimate.ProteinMgPer100g >= 0 &&
		*estimate.ProteinMgPer100g <= proteinBasisMilliGrams && utf8.RuneCountInString(estimate.SourceURL) <= maxProteinSourceURLLength &&
		validProductNutrientSource(estimate.SourceURL)
}

func normalizeMealProduct(productID *string, estimate *ProteinEstimate, exact *int, version *string) (*string, error) {
	if productID == nil {
		if estimate != nil {
			return nil, InvalidStockInput{Field: "protein_estimate"}
		}
		return nil, nil
	}
	id, valid := canonicalUUID(*productID)
	if !valid || exact != nil || version != nil {
		return nil, InvalidStockInput{Field: "product_id"}
	}
	if estimate != nil && !validProteinEstimate(estimate) {
		return nil, InvalidStockInput{Field: "protein_estimate"}
	}
	return &id, nil
}

type mealProductProtein struct {
	sourceLot string
	versionID *string
	exact     *int
	estimate  *ProteinEstimate
}

func (source mealProductProtein) estimateFields() (*int, *string) {
	if source.estimate == nil {
		return nil, nil
	}
	return source.estimate.ProteinMgPer100g, &source.estimate.SourceURL
}

func measuredProtein(grams, density int) int64 {
	return (int64(grams)*int64(density) + 50) / 100
}

func readMealProductProtein(ctx context.Context, tx pgx.Tx, account, productID string, supplied *ProteinEstimate) (mealProductProtein, error) {
	var productExists bool
	var versionID *string
	var amountMilli *int64
	var unit *string
	// A version without usable protein does not replace the latest confirmed protein observation.
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM food_products WHERE account_id=$1 AND id=$2),
		confirmed.id::text, confirmed.amount_milli, confirmed.unit
		FROM (SELECT 1) AS request LEFT JOIN LATERAL (
			SELECT version.id, nutrient.amount_milli, nutrient.unit
			FROM food_product_composition_versions version
			JOIN food_product_nutrients nutrient
				ON (nutrient.account_id, nutrient.product_id, nutrient.composition_version_id) = (version.account_id, version.product_id, version.id)
			WHERE version.source_lot_id IS NULL AND version.account_id=$1 AND version.product_id=$2 AND nutrient.nutrient_code='protein'
				AND nutrient.basis_unit='g' AND nutrient.basis_milli=$3 AND nutrient.amount_milli <= CASE nutrient.unit
					WHEN 'g' THEN $3::bigint WHEN 'mg' THEN $3::bigint*1000 END
			ORDER BY version.recorded_at DESC, version.id DESC LIMIT 1
		) AS confirmed ON true`, account, productID, proteinBasisMilliGrams).
		Scan(&productExists, &versionID, &amountMilli, &unit)
	if err != nil {
		return mealProductProtein{}, err
	}
	if !productExists {
		return mealProductProtein{}, ErrProductNotFound
	}
	if versionID != nil {
		return mealProductProtein{versionID: versionID, exact: pointProteinPer100g(amountMilli, *unit, proteinBasisMilliGrams, "g")}, nil
	}
	if supplied != nil {
		return mealProductProtein{estimate: supplied}, nil
	}
	search, err := readNutrientSearch(tx.QueryRow(ctx, nutrientSearchQuery, account, productID))
	if errors.Is(err, ErrNutrientSearchNotFound) {
		return mealProductProtein{}, nil
	}
	if err != nil {
		return mealProductProtein{}, err
	}
	if search.PackageReadingID != nil {
		reading, err := readPackageReading(tx.QueryRow(ctx, packageReadingByID+" AND source_lot_id IS NULL", account, productID, *search.PackageReadingID))
		if err != nil && !errors.Is(err, ErrPackageReadingNotFound) {
			return mealProductProtein{}, err
		}
		if estimate := packageProteinEstimate(reading); estimate != nil {
			return mealProductProtein{estimate: estimate}, nil
		}
	}
	results := search.ExternalResults
	if search.ExternalResult != nil {
		results = slices.Concat([]ExternalNutrientResult{*search.ExternalResult}, results)
	}
	for _, result := range results {
		if result.Status != "found" {
			continue
		}
		for _, code := range result.Nutrients {
			if code.NutrientCode != "protein" {
				continue
			}
			estimate := &ProteinEstimate{
				ProteinMgPer100g: pointProteinPer100g(&code.AmountMilli, code.Unit, code.BasisMilli, code.BasisUnit),
				SourceURL:        result.SourceURL,
			}
			if validProteinEstimate(estimate) {
				return mealProductProtein{estimate: estimate}, nil
			}
		}
	}
	return mealProductProtein{}, nil
}

func packageProteinEstimate(reading PackageReading) *ProteinEstimate {
	var estimate *ProteinEstimate
	var exactAmount int64
	for _, claim := range reading.Claims {
		if claim.Status != "extracted" || claim.NutrientCode != "protein" || claim.BasisMilli == nil ||
			claim.MinMilli != nil || claim.MaxMilli != nil || claim.PanelIndex < 1 || claim.PanelIndex > len(reading.Panels) {
			continue
		}
		amount, valid := pointProteinMilliMgPer100g(claim.AmountMilli, claim.Unit, *claim.BasisMilli, claim.BasisUnit)
		if !valid {
			continue
		}
		if estimate != nil {
			if exactAmount != amount {
				return nil
			}
			continue
		}
		candidate := &ProteinEstimate{
			ProteinMgPer100g: new(int((amount + 500) / 1000)),
			SourceURL:        reading.Panels[claim.PanelIndex-1].SourceURL,
		}
		if validProteinEstimate(candidate) {
			estimate, exactAmount = candidate, amount
		}
	}
	return estimate
}

func confirmPendingMealProtein(ctx context.Context, tx pgx.Tx, account string, composition ProductComposition) error {
	return confirmPendingMealProteinForLot(ctx, tx, account, composition, nil)
}

func confirmPendingMealProteinForLot(ctx context.Context, tx pgx.Tx, account string, composition ProductComposition, sourceLotID *string) error {
	var density *int
	for _, nutrient := range composition.Nutrients {
		if nutrient.NutrientCode == "protein" {
			density = pointProteinPer100g(nutrient.AmountMilli, nutrient.Unit, nutrient.BasisMilli, nutrient.BasisUnit)
			break
		}
	}
	if density == nil {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id::text, household_portion FROM meals
		WHERE account_id=$1 AND product_id=$2 AND composition_version_id IS NULL
			AND source_lot_id IS NOT DISTINCT FROM $3::uuid AND deleted_at IS NULL ORDER BY id`,
		account, composition.ProductID, sourceLotID)
	if err != nil {
		return err
	}
	type pendingMeal struct {
		id        string
		household *HouseholdPortion
	}
	pending, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (pendingMeal, error) {
		var target pendingMeal
		err := row.Scan(&target.id, &target.household)
		return target, err
	})
	if err != nil {
		return err
	}
	for _, target := range pending {
		if target.household != nil {
			target.household = new(estimateHouseholdPortion(target.household.HouseholdPortionInput, density))
		}
		meal, err := readMeal(tx.QueryRow(ctx, `UPDATE meals
			SET composition_version_id=$3, protein_mg_per_100g=$4, household_portion=$5, revision=revision+1,
				protein_estimate_mg_per_100g=NULL, protein_estimate_source_url=NULL
			WHERE account_id=$1 AND id=$2 RETURNING `+mealColumns,
			account, target.id, composition.ID, density, target.household))
		if err != nil {
			return err
		}
		snapshot, err := json.Marshal(meal)
		if err != nil {
			return err
		}
		if err := saveMealRevision(ctx, tx, account, meal, snapshot, nil); err != nil {
			return err
		}
		if err := recordChange(ctx, tx, account, meal.ID, syncUpsert, snapshot); err != nil {
			return err
		}
	}
	return nil
}
