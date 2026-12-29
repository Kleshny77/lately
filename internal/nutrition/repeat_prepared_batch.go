package nutrition

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	preparedBatchSourceLimit   = 5
	familiarRecipePreparations = 3
	repeatRequiredMacros       = 4
)

var ErrPreparedBatchPlanChanged = errors.New("prepared batch ingredient plan changed")

type PreparedBatchSource struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	PreparedAt time.Time `json:"prepared_at"`
}

type PreparedBatchRepeatPreview struct {
	Source      PreparedBatchSource             `json:"source"`
	Ingredients []PreparedBatchRepeatIngredient `json:"ingredients"`
}

type PreparedBatchRepeatIngredient struct {
	ProductID     string `json:"product_id,omitempty"`
	Name          string `json:"name,omitempty"`
	QuantityMilli int64  `json:"quantity_milli"`
	QuantityUnit  string `json:"quantity_unit"`
	Status        string `json:"status"`
	LotID         string `json:"lot_id,omitempty"`
	ExpiryStatus  string `json:"expiry_status,omitempty"`
}

type RepeatPreparedBatch struct {
	YieldGrams  *int         `json:"yield_grams,omitempty"`
	Ingredients []StockDebit `json:"ingredients"`
}

const preparedBatchSourceColumns = "id::text, name, prepared_at"
const preparedBatchSourceNameMatch = `lower(btrim(regexp_replace(name COLLATE pg_catalog.pg_unicode_fast, '[[:space:]]+', ' ', 'g'))) =
			lower($2::text COLLATE pg_catalog.pg_unicode_fast)`
const repeatSourceIngredientLots = stockLotEvidenceSources + `
	JOIN prepared_batch_ingredients b ON (b.account_id, b.lot_id) = (l.account_id, l.id)`

func readPreparedBatchSource(row pgx.Row) (PreparedBatchSource, error) {
	var source PreparedBatchSource
	err := row.Scan(&source.ID, &source.Name, &source.PreparedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return PreparedBatchSource{}, ErrPreparedBatchNotFound
	}
	source.PreparedAt = source.PreparedAt.UTC()
	return source, err
}

func normalizePreparedBatchSourceName(name string) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if !validProductName(name) {
		return "", InvalidStockInput{Field: "name"}
	}
	return name, nil
}

func (s *Store) FindPreparedBatchSources(ctx context.Context, account, name string) ([]PreparedBatchSource, error) {
	name, err := normalizePreparedBatchSourceName(name)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT `+preparedBatchSourceColumns+` FROM prepared_batches
		WHERE account_id=$1 AND `+preparedBatchSourceNameMatch+`
		ORDER BY prepared_at DESC, id DESC LIMIT $3`, account, name, preparedBatchSourceLimit)
	if err != nil {
		return nil, err
	}
	sources, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (PreparedBatchSource, error) {
		return readPreparedBatchSource(row)
	})
	return sources, err
}

// ResolvePreparedRecipeSource selects a proven recipe after an explicit request or three saved preparations.
// The display list is bounded, but every matching preparation must have the same proven ingredients.
func (s *Store) ResolvePreparedRecipeSource(ctx context.Context, account, name string, sameRecipe bool) (PreparedBatchSource, bool, error) {
	name, err := normalizePreparedBatchSourceName(name)
	if err != nil {
		return PreparedBatchSource{}, false, err
	}
	minimumPreparations := familiarRecipePreparations
	if sameRecipe {
		minimumPreparations = 1
	}
	source, err := readPreparedBatchSource(s.db.QueryRow(ctx, `WITH matching AS (
		SELECT id, account_id, name, prepared_at FROM prepared_batches
		WHERE account_id=$1 AND `+preparedBatchSourceNameMatch+`
	), quantities AS (
		SELECT b.batch_id, p.id AS product_id, b.quantity_unit, sum(b.quantity_milli) AS quantity_milli,
			bool_and(p.identity IS NOT NULL) AS verified
		`+repeatSourceIngredientLots+`
		JOIN matching m ON (m.account_id, m.id) = (b.account_id, b.batch_id)
		GROUP BY b.batch_id, p.id, b.quantity_unit
	), recipes AS (
		SELECT batch_id,
			jsonb_agg(jsonb_build_array(product_id, quantity_unit, quantity_milli) ORDER BY product_id, quantity_unit) AS ingredients
		FROM quantities GROUP BY batch_id
		HAVING bool_and(verified AND quantity_milli <= 9223372036854775807)
	), representative AS (
		SELECT m.id, m.name, m.prepared_at, r.ingredients FROM matching m
		LEFT JOIN recipes r ON r.batch_id=m.id
		ORDER BY m.prepared_at DESC, m.id DESC LIMIT 1
	)
	SELECT `+preparedBatchSourceColumns+` FROM representative source
	WHERE source.ingredients IS NOT NULL AND (SELECT count(*) FROM matching) >= $3 AND NOT EXISTS (
		SELECT 1 FROM matching m LEFT JOIN recipes r ON r.batch_id=m.id
		WHERE r.ingredients IS DISTINCT FROM source.ingredients
	)`, account, name, minimumPreparations))
	if errors.Is(err, ErrPreparedBatchNotFound) {
		return PreparedBatchSource{}, false, nil
	}
	return source, err == nil, err
}

func (s *Store) PreviewPreparedBatchRepeat(ctx context.Context, account, sourceID string) (PreparedBatchRepeatPreview, error) {
	sourceID, valid := canonicalUUID(sourceID)
	if !valid {
		return PreparedBatchRepeatPreview{}, ErrPreparedBatchNotFound
	}
	var result PreparedBatchRepeatPreview
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		source, err := readPreparedBatchSource(tx.QueryRow(ctx, `SELECT `+preparedBatchSourceColumns+`
			FROM prepared_batches WHERE account_id=$1 AND id=$2`, account, sourceID))
		if err != nil {
			return err
		}
		result, err = s.readPreparedBatchRepeatPlan(ctx, tx, account, source, time.Now())
		return err
	})
	return result, err
}

func (s *Store) RepeatPreparedBatch(ctx context.Context, account, operation, sourceID string, input RepeatPreparedBatch) (PreparedBatch, error) {
	sourceID, valid := canonicalUUID(sourceID)
	if !valid {
		return PreparedBatch{}, ErrPreparedBatchNotFound
	}
	ingredients, err := normalizePreparedBatchIngredients(input.YieldGrams, input.Ingredients)
	if err != nil {
		return PreparedBatch{}, err
	}
	sortPreparedRepeatDebits(ingredients)
	input.Ingredients = ingredients
	fingerprint, err := json.Marshal(struct {
		SourceID string `json:"source_id"`
		RepeatPreparedBatch
	}{sourceID, input})
	if err != nil {
		return PreparedBatch{}, err
	}
	return s.createPreparedBatchOperation(ctx, account, operation, sha256.Sum256(fingerprint), func(tx pgx.Tx) (CreatePreparedBatch, error) {
		source, err := readPreparedBatchSource(tx.QueryRow(ctx, `SELECT `+preparedBatchSourceColumns+`
			FROM prepared_batches WHERE account_id=$1 AND id=$2`, account, sourceID))
		if err != nil {
			return CreatePreparedBatch{}, err
		}
		if err := lockPreparedBatchRepeatLots(ctx, tx, account, input.Ingredients); err != nil {
			return CreatePreparedBatch{}, err
		}
		preview, err := s.readPreparedBatchRepeatPlan(ctx, tx, account, source, time.Now())
		if err != nil {
			return CreatePreparedBatch{}, err
		}
		debits := make([]StockDebit, 0, len(preview.Ingredients))
		for _, ingredient := range preview.Ingredients {
			if ingredient.Status != "matched" {
				return CreatePreparedBatch{}, ErrPreparedBatchPlanChanged
			}
			debits = append(debits, StockDebit{LotID: ingredient.LotID, QuantityMilli: ingredient.QuantityMilli, QuantityUnit: ingredient.QuantityUnit})
		}
		sortPreparedRepeatDebits(debits)
		if !slices.Equal(debits, input.Ingredients) {
			return CreatePreparedBatch{}, ErrPreparedBatchPlanChanged
		}
		return CreatePreparedBatch{Name: source.Name, YieldGrams: input.YieldGrams, Ingredients: input.Ingredients}, nil
	})
}

func sortPreparedRepeatDebits(debits []StockDebit) {
	slices.SortFunc(debits, func(a, b StockDebit) int { return strings.Compare(a.LotID, b.LotID) })
}

func lockPreparedBatchRepeatLots(ctx context.Context, tx pgx.Tx, account string, ingredients []StockDebit) error {
	// Expiry changes can take a lot row lock without taking the account write lock.
	ids := make([]string, len(ingredients))
	for index, ingredient := range ingredients {
		ids[index] = ingredient.LotID
	}
	rows, err := tx.Query(ctx, `SELECT id FROM inventory_lots WHERE account_id=$1 AND id=ANY($2::text[]::uuid[])
		ORDER BY id FOR UPDATE`, account, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	locked := 0
	for rows.Next() {
		locked++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if locked != len(ingredients) {
		return ErrPreparedBatchPlanChanged
	}
	return nil
}

type preparedRepeatProductUnit struct {
	product string
	unit    string
}

type preparedRepeatLot struct {
	id           string
	quantity     int64
	expiryStatus string
}

func (s *Store) readPreparedBatchRepeatPlan(ctx context.Context, tx pgx.Tx, account string, source PreparedBatchSource, at time.Time) (PreparedBatchRepeatPreview, error) {
	ingredients, err := readRepeatSourceIngredients(ctx, tx, account, source.ID)
	if err != nil {
		return PreparedBatchRepeatPreview{}, err
	}
	expected := make(map[preparedRepeatProductUnit]struct{})
	var products []string
	for _, ingredient := range ingredients {
		if ingredient.ProductID != "" {
			expected[preparedRepeatProductUnit{ingredient.ProductID, ingredient.QuantityUnit}] = struct{}{}
			products = append(products, ingredient.ProductID)
		}
	}
	result := PreparedBatchRepeatPreview{Source: source, Ingredients: ingredients}
	if len(expected) == 0 {
		return result, nil
	}
	lots, err := readRepeatCurrentLots(ctx, tx, account, products, expected, at, s.inventoryDay(at))
	if err != nil {
		return PreparedBatchRepeatPreview{}, err
	}
	composition, err := readRepeatCompositionCoverage(ctx, tx, account, products)
	if err != nil {
		return PreparedBatchRepeatPreview{}, err
	}
	for index := range result.Ingredients {
		ingredient := &result.Ingredients[index]
		if ingredient.ProductID == "" {
			continue
		}
		key := preparedRepeatProductUnit{ingredient.ProductID, ingredient.QuantityUnit}
		candidates := lots[key]
		switch {
		case len(candidates) == 0:
			ingredient.Status = "stock_unavailable"
		case len(candidates) > 1:
			ingredient.Status = "ambiguous"
		case candidates[0].quantity < ingredient.QuantityMilli:
			ingredient.Status = "stock_unavailable"
		case composition[key] != repeatRequiredMacros:
			ingredient.Status = "composition_unknown"
		default:
			ingredient.Status = "matched"
			ingredient.LotID, ingredient.ExpiryStatus = candidates[0].id, candidates[0].expiryStatus
		}
	}
	return result, nil
}

func readRepeatSourceIngredients(ctx context.Context, tx pgx.Tx, account, sourceID string) ([]PreparedBatchRepeatIngredient, error) {
	rows, err := tx.Query(ctx, `SELECT COALESCE(p.id::text, ''), COALESCE(p.name, i.name, l.manual_name, ''),
		p.identity IS NOT NULL, b.quantity_milli, b.quantity_unit `+repeatSourceIngredientLots+`
		WHERE b.account_id=$1 AND b.batch_id=$2 ORDER BY b.position`, account, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ingredients := []PreparedBatchRepeatIngredient{}
	positions := make(map[preparedRepeatProductUnit]int)
	for rows.Next() {
		var ingredient PreparedBatchRepeatIngredient
		var verified bool
		if err := rows.Scan(&ingredient.ProductID, &ingredient.Name, &verified, &ingredient.QuantityMilli, &ingredient.QuantityUnit); err != nil {
			return nil, err
		}
		if !verified {
			ingredient.ProductID, ingredient.Status = "", "product_unknown"
			ingredients = append(ingredients, ingredient)
			continue
		}
		key := preparedRepeatProductUnit{ingredient.ProductID, ingredient.QuantityUnit}
		if index, exists := positions[key]; exists {
			previous := &ingredients[index].QuantityMilli
			if *previous > math.MaxInt64-ingredient.QuantityMilli {
				return nil, ErrPreparedBatchPlanChanged
			}
			*previous += ingredient.QuantityMilli
			continue
		}
		positions[key] = len(ingredients)
		ingredients = append(ingredients, ingredient)
	}
	return ingredients, rows.Err()
}

func readRepeatCurrentLots(ctx context.Context, tx pgx.Tx, account string, products []string, expected map[preparedRepeatProductUnit]struct{},
	at time.Time, localDay string,
) (map[preparedRepeatProductUnit][]preparedRepeatLot, error) {
	counts, err := currentStockCountEvidence(ctx, tx, account, purchasedProductQuery{})
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+stockLotEvidenceColumns+`,
		l.id::text, l.quantity_unit, l.remaining_quantity_milli, `+stockLotPurchaseTime+`, l.received_at,
		to_char(l.expires_on, 'YYYY-MM-DD') `+stockLotEvidenceSources+`
		WHERE l.account_id=$1 AND p.id=ANY($2::text[]::uuid[]) AND l.remaining_quantity_milli>0
			AND `+stockLotPurchaseTime+` <= $3 AND l.received_at <= $3`, account, products, at)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[preparedRepeatProductUnit][]preparedRepeatLot)
	for rows.Next() {
		var evidence stockProductEvidence
		var lot preparedRepeatLot
		var unit string
		var expiresOn *string
		var purchased, received time.Time
		p := &evidence.product
		if err := rows.Scan(&p.ID, &p.Name, &p.Identity, &evidence.lotName, &evidence.receiptIdentity,
			&lot.id, &unit, &lot.quantity, &purchased, &received, &expiresOn); err != nil {
			return nil, err
		}
		key := preparedRepeatProductUnit{p.ID, unit}
		if _, used := expected[key]; !used || p.Identity == nil || len(result[key]) >= 2 {
			continue
		}
		lot.expiryStatus = stockExpiryStatus(expiresOn, localDay)
		exact, possible := stockAvailabilityCountCoverage(counts, evidence, unit, purchased, received)
		if lot.expiryStatus != "expired" && !exact && !possible && !stockIdentityConflict(evidence) {
			result[key] = append(result[key], lot)
		}
	}
	return result, rows.Err()
}

func readRepeatCompositionCoverage(ctx context.Context, tx pgx.Tx, account string, products []string) (map[preparedRepeatProductUnit]int, error) {
	rows, err := tx.Query(ctx, `SELECT p.id::text, n.basis_unit, n.nutrient_code, n.unit FROM food_products p
		JOIN LATERAL (
			SELECT id FROM food_product_composition_versions WHERE source_lot_id IS NULL AND account_id=p.account_id AND product_id=p.id
			ORDER BY recorded_at DESC, id DESC LIMIT 1
		) latest ON true
		JOIN food_product_nutrients n ON (n.account_id, n.product_id, n.composition_version_id) = (p.account_id, p.id, latest.id)
		WHERE p.account_id=$1 AND p.id=ANY($2::text[]::uuid[]) AND n.amount_milli IS NOT NULL
			AND n.nutrient_code IN ('energy','protein','fat','carbohydrate')`, account, products)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	coverage := make(map[preparedRepeatProductUnit]int)
	for rows.Next() {
		var key preparedRepeatProductUnit
		var code, unit string
		if err := rows.Scan(&key.product, &key.unit, &code, &unit); err != nil {
			return nil, err
		}
		if _, divisor := preparedNutrientScale(code, unit); divisor != 0 {
			// A stored composition has at most one row per nutrient code.
			coverage[key]++
		}
	}
	return coverage, rows.Err()
}
