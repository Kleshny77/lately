package nutrition

import (
	"context"
	"math/big"

	"github.com/jackc/pgx/v5"
)

const maxPreparedProteinMg = 100_000_000

// Select one version per verified product and read every ingredient in one snapshot.
const preparedPortionProteinQuery = `SELECT i.quantity_milli, i.quantity_unit, n.amount_milli, n.unit, n.basis_milli, n.basis_unit
	FROM prepared_batch_ingredients i
	JOIN inventory_lots l ON (l.account_id, l.id) = (i.account_id, i.lot_id)
	LEFT JOIN food_receipt_items r ON (r.account_id, r.receipt_id, r.position) = (l.account_id, l.receipt_id, l.item_position)
	LEFT JOIN LATERAL (
		SELECT v.id FROM food_product_composition_versions v
		WHERE v.account_id=l.account_id AND v.product_id=COALESCE(l.manual_product_id, r.product_id)
		ORDER BY v.recorded_at DESC, v.id DESC LIMIT 1
	) latest ON true
	LEFT JOIN food_product_nutrients n ON (n.account_id, n.product_id, n.composition_version_id) =
		(l.account_id, COALESCE(l.manual_product_id, r.product_id), latest.id) AND n.nutrient_code='protein'
	WHERE i.account_id=$1 AND i.batch_id=$2`

func preparedPortionProtein(ctx context.Context, tx pgx.Tx, account, batchID string, eaten *big.Rat) (*int, error) {
	rows, err := tx.Query(ctx, preparedPortionProteinQuery, account, batchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	hasIngredient, allKnown := false, true
	var protein big.Rat
	for rows.Next() {
		hasIngredient = true
		var amount, basis *int64
		var unit, basisUnit *string
		var quantity int64
		var quantityUnit string
		if err := rows.Scan(&quantity, &quantityUnit, &amount, &unit, &basis, &basisUnit); err != nil {
			return nil, err
		}
		if amount == nil || unit == nil || basis == nil || basisUnit == nil || *basisUnit != quantityUnit {
			allKnown = false
			continue
		}
		var scale int64
		switch *unit {
		case "g":
			scale = 1
		case "mg":
			scale = 1_000
		case "ug":
			scale = 1_000_000
		default:
			allKnown = false
			continue
		}
		ingredient := big.NewRat(*amount, scale)
		ingredient.Mul(ingredient, big.NewRat(quantity, *basis))
		protein.Add(&protein, ingredient)
	}
	if err := rows.Err(); err != nil || !hasIngredient || !allKnown {
		return nil, err
	}

	protein.Mul(&protein, eaten)
	if protein.Cmp(big.NewRat(maxPreparedProteinMg, 1)) > 0 {
		return nil, nil
	}
	rounded := int(roundPreparedAmount(&protein).Int64())
	return &rounded, nil
}
