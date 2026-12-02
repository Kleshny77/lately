package nutrition

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	householdMilliScale          = 1_000
	maxHouseholdAmountMilli      = 100_000_000
	maxHouseholdMassMilliGrams   = 100_000_000
	maxHouseholdProteinPer100g   = 100_000
	proteinBasisMilliGrams       = 100_000
	householdSourceTextMaxLength = 500
	householdEvidenceMaxLength   = 300
)

type AmountRange struct {
	Min int64 `json:"min"`
	Max int64 `json:"max"`
}

type HouseholdEvidence struct {
	Kind                  string      `json:"kind"`
	Description           string      `json:"description"`
	MassPerUnitMilliGrams AmountRange `json:"mass_per_unit_milli_grams"`
}

type HouseholdPortionInput struct {
	Unit             string             `json:"unit"`
	QuantityMinMilli int64              `json:"quantity_min_milli"`
	QuantityMaxMilli int64              `json:"quantity_max_milli"`
	SourceText       string             `json:"source_text"`
	Evidence         *HouseholdEvidence `json:"evidence,omitempty"`
}

type HouseholdPortion struct {
	HouseholdPortionInput
	MassStatus         string       `json:"mass_status"`
	MassMilliGrams     *AmountRange `json:"mass_milli_grams,omitempty"`
	EstimatedProteinMg *AmountRange `json:"estimated_protein_mg,omitempty"`
}

type CreateHouseholdMeal struct {
	Name                 string                 `json:"name"`
	Date                 string                 `json:"date"`
	HouseholdPortion     *HouseholdPortionInput `json:"household_portion"`
	ProteinMgPer100g     *int                   `json:"protein_mg_per_100g,omitempty"`
	CompositionVersionID *string                `json:"composition_version_id,omitempty"`
	ProductID            *string                `json:"product_id,omitempty"`
	ProteinEstimate      *ProteinEstimate       `json:"protein_estimate,omitempty"`
}

func validHouseholdUnit(unit string) bool {
	switch unit {
	case "piece", "cube", "pinch", "teaspoon", "tablespoon", "cup", "ml", "portion":
		return true
	default:
		return false
	}
}

func validHouseholdEvidenceKind(kind string) bool {
	switch kind {
	case "packaging", "personal_measure", "reference", "estimate":
		return true
	default:
		return false
	}
}

func validHouseholdText(text string, maxLength int) bool {
	return text != "" && utf8.ValidString(text) && !strings.ContainsRune(text, 0) && utf8.RuneCountInString(text) <= maxLength
}

func (portion HouseholdPortionInput) massProducts() AmountRange {
	return AmountRange{
		Min: portion.QuantityMinMilli * portion.Evidence.MassPerUnitMilliGrams.Min,
		Max: portion.QuantityMaxMilli * portion.Evidence.MassPerUnitMilliGrams.Max,
	}
}

func normalizeHouseholdPortion(input *HouseholdPortionInput) (HouseholdPortionInput, error) {
	invalid := InvalidStockInput{Field: "household_portion"}
	if input == nil {
		return HouseholdPortionInput{}, invalid
	}
	portion := *input
	portion.SourceText = strings.TrimSpace(portion.SourceText)
	if !validHouseholdUnit(portion.Unit) || !validHouseholdText(portion.SourceText, householdSourceTextMaxLength) ||
		portion.QuantityMinMilli < 1 || portion.QuantityMinMilli > portion.QuantityMaxMilli ||
		portion.QuantityMaxMilli > maxHouseholdAmountMilli {
		return HouseholdPortionInput{}, invalid
	}
	if portion.Evidence != nil {
		evidence := *portion.Evidence
		evidence.Description = strings.TrimSpace(evidence.Description)
		mass := evidence.MassPerUnitMilliGrams
		if !validHouseholdEvidenceKind(evidence.Kind) || !validHouseholdText(evidence.Description, householdEvidenceMaxLength) ||
			mass.Min < 1 || mass.Min > mass.Max || mass.Max > maxHouseholdAmountMilli {
			return HouseholdPortionInput{}, invalid
		}
		portion.Evidence = &evidence
		if portion.massProducts().Max > maxHouseholdMassMilliGrams*householdMilliScale {
			return HouseholdPortionInput{}, invalid
		}
	}
	return portion, nil
}

func outwardHouseholdRange(products AmountRange, divisor int64) AmountRange {
	return AmountRange{Min: products.Min / divisor, Max: (products.Max + divisor - 1) / divisor}
}

func estimateHouseholdPortion(input HouseholdPortionInput, protein *int) HouseholdPortion {
	portion := HouseholdPortion{HouseholdPortionInput: input, MassStatus: "unknown"}
	if input.Evidence == nil {
		return portion
	}
	products := input.massProducts()
	mass := outwardHouseholdRange(products, householdMilliScale)
	portion.MassStatus = "estimated"
	portion.MassMilliGrams = &mass
	if protein != nil {
		// The checked raw mass bound keeps both multiplications within int64.
		// Round protein from the original products so mass display rounding cannot widen it.
		density := int64(*protein)
		estimated := outwardHouseholdRange(AmountRange{Min: products.Min * density, Max: products.Max * density},
			householdMilliScale*proteinBasisMilliGrams)
		portion.EstimatedProteinMg = &estimated
	}
	return portion
}

func (s *Store) CreateHouseholdMeal(ctx context.Context, account, operation string, input CreateHouseholdMeal) (Meal, error) {
	input.Name = strings.TrimSpace(input.Name)
	date, err := time.Parse(time.DateOnly, input.Date)
	switch {
	case !validProductName(input.Name):
		return Meal{}, InvalidStockInput{Field: "name"}
	case err != nil || date.Year() < 1 || date.Format(time.DateOnly) != input.Date:
		return Meal{}, InvalidStockInput{Field: "date"}
	case input.ProteinMgPer100g != nil && (*input.ProteinMgPer100g < 0 || *input.ProteinMgPer100g > maxHouseholdProteinPer100g):
		return Meal{}, InvalidStockInput{Field: "protein_mg_per_100g"}
	}
	portion, err := normalizeHouseholdPortion(input.HouseholdPortion)
	if err != nil {
		return Meal{}, err
	}
	input.HouseholdPortion = &portion
	productID, err := normalizeMealProduct(input.ProductID, input.ProteinEstimate, input.ProteinMgPer100g, input.CompositionVersionID)
	if err != nil {
		return Meal{}, err
	}
	input.ProductID = productID
	var version pgtype.UUID
	if input.CompositionVersionID != nil {
		versionID, valid := canonicalUUID(*input.CompositionVersionID)
		if !valid || version.Scan(versionID) != nil {
			return Meal{}, InvalidStockInput{Field: "composition_version_id"}
		}
		if input.ProteinMgPer100g != nil {
			return Meal{}, ErrMealProteinConflict
		}
		input.CompositionVersionID = &versionID
	}
	meal, err := s.apply(ctx, account, operation, "create_household_meal", input, syncUpsert, func(tx pgx.Tx) (Meal, error) {
		if input.ProductID != nil {
			source, err := readMealProductProtein(ctx, tx, account, *input.ProductID, input.ProteinEstimate)
			if err != nil {
				return Meal{}, err
			}
			density, estimateURL := source.estimateFields()
			portionProtein := source.exact
			if source.estimate != nil {
				portionProtein = density
			}
			return readMeal(tx.QueryRow(ctx, `INSERT INTO meals
				(account_id, name, event_date, protein_mg_per_100g, composition_version_id, household_portion,
					product_id, protein_estimate_mg_per_100g, protein_estimate_source_url)
				VALUES ($1,$2,$3::text::date,$4,$5,$6,$7,$8,$9) RETURNING `+mealColumns,
				account, input.Name, input.Date, source.exact, source.versionID, estimateHouseholdPortion(portion, portionProtein),
				input.ProductID, density, estimateURL))
		}
		protein := input.ProteinMgPer100g
		if version.Valid {
			var err error
			protein, err = mealCompositionProtein(ctx, tx, account, version)
			if err != nil {
				return Meal{}, err
			}
		}
		estimate := estimateHouseholdPortion(portion, protein)
		return readMeal(tx.QueryRow(ctx, `INSERT INTO meals
			(account_id, name, event_date, protein_mg_per_100g, composition_version_id, household_portion)
			VALUES ($1,$2,$3::text::date,$4,$5,$6) RETURNING `+householdMealColumns+absentMealProductColumns+absentMealConsumedAtColumn,
			account, input.Name, input.Date, protein, version, estimate))
	})
	if err != nil {
		return Meal{}, err
	}
	return meal, nil
}
