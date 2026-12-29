package nutrition

import (
	"context"
	"math/big"

	"github.com/jackc/pgx/v5"
)

const maxPreparedProteinMg = 100_000_000

type PreparedPortionNutrition struct {
	MealID    string                    `json:"meal_id"`
	Revision  int64                     `json:"revision"`
	Nutrients []PreparedPortionNutrient `json:"nutrients"`
}

type PreparedPortionNutrient struct {
	NutrientCode string `json:"nutrient_code"`
	Unit         string `json:"unit"`
	Amount       string `json:"amount"`
}

// Select one current composition per verified product and keep ingredients without evidence.
const preparedPortionIngredientNutrients = `SELECT i.position, i.quantity_milli, i.quantity_unit,
		n.nutrient_code, n.amount_milli, n.unit, n.basis_milli, n.basis_unit
	FROM prepared_batch_ingredients i
	JOIN inventory_lots l ON (l.account_id, l.id) = (i.account_id, i.lot_id)
	LEFT JOIN food_receipt_items r ON (r.account_id, r.receipt_id, r.position) = (l.account_id, l.receipt_id, l.item_position)
	LEFT JOIN LATERAL (
		SELECT v.id FROM food_product_composition_versions v
		WHERE v.source_lot_id IS NULL AND v.account_id=l.account_id AND v.product_id=COALESCE(l.manual_product_id, r.product_id)
		ORDER BY v.recorded_at DESC, v.id DESC LIMIT 1
	) latest ON true
	LEFT JOIN food_product_nutrients n ON (n.account_id, n.product_id, n.composition_version_id) =
		(l.account_id, COALESCE(l.manual_product_id, r.product_id), latest.id)
	WHERE i.account_id=$1 AND i.batch_id=$2`

func calculatePreparedPortionNutrients(ctx context.Context, tx pgx.Tx, account, batchID string, eaten *big.Rat) (*int, []PreparedPortionNutrient, error) {
	rows, err := tx.Query(ctx, preparedPortionIngredientNutrients, account, batchID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	type nutrientTotal struct {
		unit        string
		amount      big.Rat
		ingredients map[int]struct{}
	}
	ingredients := make(map[int]struct{})
	totals := make(map[string]*nutrientTotal)
	for rows.Next() {
		var position int
		var quantity int64
		var quantityUnit string
		var code, unit, basisUnit *string
		var amount, basis *int64
		if err := rows.Scan(&position, &quantity, &quantityUnit, &code, &amount, &unit, &basis, &basisUnit); err != nil {
			return nil, nil, err
		}
		ingredients[position] = struct{}{}
		if code == nil || amount == nil || unit == nil || basis == nil || basisUnit == nil || *basisUnit != quantityUnit {
			continue
		}
		canonicalUnit, divisor := preparedNutrientScale(*code, *unit)
		if divisor == 0 {
			continue
		}
		total := totals[*code]
		if total == nil {
			total = &nutrientTotal{unit: canonicalUnit, ingredients: make(map[int]struct{})}
			totals[*code] = total
		}
		if _, counted := total.ingredients[position]; counted {
			continue
		}
		total.ingredients[position] = struct{}{}
		point := big.NewRat(*amount, divisor)
		point.Mul(point, big.NewRat(quantity, *basis))
		total.amount.Add(&total.amount, point)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	var protein *int
	var nutrients []PreparedPortionNutrient
	for code, total := range totals {
		if len(total.ingredients) != len(ingredients) {
			continue
		}
		portion := new(big.Rat).Mul(&total.amount, eaten)
		// Match the regular meal report while keeping protein compatible with its saved milligrams.
		decimalPlaces := 12
		switch code {
		case "energy", "fat", "carbohydrate":
			decimalPlaces = 6
		case "protein":
			mg := new(big.Rat).Mul(portion, big.NewRat(1_000, 1))
			if mg.Cmp(big.NewRat(maxPreparedProteinMg, 1)) > 0 {
				continue
			}
			rounded := roundPreparedAmount(mg).Int64()
			protein = new(int(rounded))
			portion = big.NewRat(rounded, 1_000)
			decimalPlaces = 3
		}
		nutrients = append(nutrients, PreparedPortionNutrient{NutrientCode: code, Unit: total.unit, Amount: portion.FloatString(decimalPlaces)})
	}
	return protein, nutrients, nil
}

func preparedNutrientScale(code, unit string) (string, int64) {
	if code == "energy" {
		switch unit {
		case "kcal":
			return "kcal", 1_000
		case "kj":
			return "kcal", 4_184
		}
		return "", 0
	}
	switch unit {
	case "g":
		return "g", 1_000
	case "mg":
		return "g", 1_000_000
	case "ug":
		return "g", 1_000_000_000
	}
	return "", 0
}

func savePreparedPortionNutrients(ctx context.Context, tx pgx.Tx, account string, meal Meal, nutrients []PreparedPortionNutrient) error {
	if len(nutrients) == 0 {
		return nil
	}
	codes := make([]string, len(nutrients))
	units := make([]string, len(nutrients))
	amounts := make([]string, len(nutrients))
	for index, nutrient := range nutrients {
		codes[index], units[index], amounts[index] = nutrient.NutrientCode, nutrient.Unit, nutrient.Amount
	}
	_, err := tx.Exec(ctx, `INSERT INTO prepared_portion_nutrients (account_id, meal_id, revision, nutrient_code, unit, amount)
		SELECT $1::text, $2::uuid, $3::bigint, nutrient_code, unit, amount::numeric
		FROM unnest($4::text[], $5::text[], $6::text[]) AS nutrients(nutrient_code, unit, amount)`,
		account, meal.ID, meal.Revision, codes, units, amounts)
	return err
}

// Only the active revision contributes to reports. Older portions can still have saved protein.
const preparedMealNutrientPortionsSQL = `
		SELECT n.nutrient_code, n.unit, n.amount AS portion
		FROM prepared_portion_nutrients n
		WHERE meals.prepared_batch_id IS NOT NULL AND (n.account_id, n.meal_id, n.revision) =
			(meals.account_id, meals.id, meals.revision)
		UNION ALL
		SELECT 'protein', 'g', meals.prepared_protein_mg::numeric / 1000
		WHERE meals.prepared_batch_id IS NOT NULL AND meals.prepared_protein_mg IS NOT NULL AND NOT EXISTS (
			SELECT 1 FROM prepared_portion_nutrients n
			WHERE (n.account_id, n.meal_id, n.revision) = (meals.account_id, meals.id, meals.revision)
				AND n.nutrient_code = 'protein'
		)
`

func (s *Store) PreparedPortionNutrients(ctx context.Context, account, mealID string) (PreparedPortionNutrition, error) {
	id, valid := canonicalUUID(mealID)
	if !valid {
		return PreparedPortionNutrition{}, ErrNotFound
	}
	rows, err := s.db.Query(ctx, `SELECT meals.revision, meals.prepared_batch_id IS NOT NULL,
		n.nutrient_code, n.unit, trim_scale(n.portion)::text
		FROM meals LEFT JOIN LATERAL (`+preparedMealNutrientPortionsSQL+`) n ON true
		WHERE meals.account_id=$1 AND meals.id=$2 AND meals.deleted_at IS NULL
		ORDER BY n.nutrient_code COLLATE "C"`, account, id)
	if err != nil {
		return PreparedPortionNutrition{}, err
	}
	defer rows.Close()
	result := PreparedPortionNutrition{MealID: id, Nutrients: []PreparedPortionNutrient{}}
	for rows.Next() {
		var prepared bool
		var code, unit, amount *string
		if err := rows.Scan(&result.Revision, &prepared, &code, &unit, &amount); err != nil {
			return PreparedPortionNutrition{}, err
		}
		if !prepared {
			return PreparedPortionNutrition{}, ErrMealHasNoPreparedPortion
		}
		if code != nil {
			result.Nutrients = append(result.Nutrients, PreparedPortionNutrient{*code, *unit, *amount})
		}
	}
	if err := rows.Err(); err != nil {
		return PreparedPortionNutrition{}, err
	}
	if result.Revision == 0 {
		return PreparedPortionNutrition{}, ErrNotFound
	}
	return result, nil
}
