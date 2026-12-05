package nutrition

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var errNutrientClaimLost = errors.New("nutrient search claim lost")

func readNutrientSearchPackage(ctx context.Context, tx pgx.Tx, job nutrientSearchJob, local localNutrientEvidence) (*PackageReading, error) {
	if local.packageReadingID == nil {
		return nil, nil
	}
	reading, err := readPackageReading(tx.QueryRow(ctx, packageReadingByID, job.account, job.productID, *local.packageReadingID))
	return &reading, err
}

func (s *Store) finishNutrientClaim(ctx context.Context, claim externalNutrientClaim, configured []configuredNutrientSource) (bool, error) {
	job := claim.job
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// Follow the same order as owners editing labels and compositions.
		if err := lockAccountWrites(ctx, tx, job.account); err != nil {
			return err
		}
		product, err := lockNutrientSearchProduct(ctx, tx, job.account, job.productID)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(product.Identity, claim.identity) {
			return errNutrientClaimLost
		}
		var leased bool
		err = tx.QueryRow(ctx, `SELECT claim_until > statement_timestamp() FROM product_nutrient_searches
			WHERE id=$1 AND account_id=$2 AND product_id=$3 AND claim_token=$4 FOR UPDATE`,
			job.id, job.account, job.productID, claim.token).Scan(&leased)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !leased {
			return errNutrientClaimLost
		}
		if err != nil {
			return err
		}

		local, err := readLocalNutrientEvidence(ctx, tx, job)
		if err != nil {
			return err
		}
		reading, err := readNutrientSearchPackage(ctx, tx, job, local)
		if err != nil {
			return err
		}
		attempts, err := readNutrientSourceAttempts(ctx, tx, job.id)
		if err != nil {
			return err
		}
		points := confirmedNutrientEvidence(product.Identity, reading, availableOfficialNutrients(configured, attempts))
		changed, err := confirmMissingNutrients(ctx, tx, job, local, points)
		if err != nil {
			return err
		}
		if changed {
			local, err = readLocalNutrientEvidence(ctx, tx, job)
			if err != nil {
				return err
			}
		}
		outcome, cancelled := nutrientSourceOutcome(local, configured, attempts)
		outcome.claimToken = &claim.token
		finished, err := finishNutrientSourcePass(ctx, tx, job, local, outcome, cancelled)
		if err != nil {
			return err
		}
		if !finished {
			// A lease can expire while saving the new snapshot. Roll back
			// its version and any resulting meal changes with the attempt.
			return errNutrientClaimLost
		}
		return nil
	})
	if errors.Is(err, errNutrientClaimLost) {
		return true, nil
	}
	return err == nil, err
}

func availableOfficialNutrients(configured []configuredNutrientSource, attempts map[string]nutrientSourceAttempt) []ExternalNutrientResult {
	// An equally trusted source may still report a disagreement after a
	// temporary failure. Wait for its scheduled attempt before committing.
	pending := make(map[string]bool)
	for _, source := range configured {
		if source.official && attempts[source.name].nextAttemptAt != nil {
			for _, code := range source.supported {
				pending[code] = true
			}
		}
	}
	var results []ExternalNutrientResult
	for _, attempt := range attempts {
		result := attempt.result
		if !result.OfficialLabel {
			continue
		}
		result.Nutrients = slices.DeleteFunc(slices.Clone(result.Nutrients), func(value ExternalNutrientCandidate) bool {
			return pending[value.NutrientCode]
		})
		results = append(results, result)
	}
	slices.SortFunc(results, func(a, b ExternalNutrientResult) int { return strings.Compare(a.Source, b.Source) })
	return results
}

func confirmMissingNutrients(ctx context.Context, tx pgx.Tx, job nutrientSearchJob, local localNutrientEvidence, points []ProductNutrientInput) (bool, error) {
	if len(points) == 0 {
		return false, nil
	}
	var productUUID pgtype.UUID
	if err := productUUID.Scan(job.productID); err != nil {
		return false, err
	}
	input := ProductCompositionInput{SourceURL: points[0].SourceURL}
	if local.latestCompositionVersionID != nil {
		var versionUUID pgtype.UUID
		if err := versionUUID.Scan(*local.latestCompositionVersionID); err != nil {
			return false, err
		}
		current, err := readProductComposition(ctx, tx, job.account, productUUID, versionUUID)
		if err != nil {
			return false, err
		}
		input.SourceURL = current.SourceURL
		for _, nutrient := range current.Nutrients {
			input.Nutrients = append(input.Nutrients, nutrient.ProductNutrientInput)
		}
	}

	added := make([]string, 0, len(points))
	for _, point := range points {
		index := slices.IndexFunc(input.Nutrients, func(current ProductNutrientInput) bool {
			return current.NutrientCode == point.NutrientCode
		})
		if index < 0 {
			input.Nutrients = append(input.Nutrients, point)
		} else if input.Nutrients[index].AmountMilli == nil && input.Nutrients[index].Range == nil {
			input.Nutrients[index] = point
		} else {
			continue
		}
		added = append(added, point.NutrientCode)
	}
	if len(added) == 0 {
		return false, nil
	}
	composition, err := saveProductComposition(ctx, tx, job.account, productUUID, input)
	if err != nil {
		return false, err
	}
	if slices.Contains(added, "protein") {
		if err := confirmPendingMealProtein(ctx, tx, job.account, composition); err != nil {
			return false, err
		}
	}
	return true, nil
}
