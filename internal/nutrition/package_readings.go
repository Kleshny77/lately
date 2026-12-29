package nutrition

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"lately/internal/packagelabel"
)

var (
	ErrPackageReadingNotFound  = errors.New("package reading not found")
	ErrPackageIdentityMismatch = errors.New("package identity does not match the product")
)

type InvalidPackageReading struct{ Field string }

func (InvalidPackageReading) Error() string { return "invalid package reading" }

type PackageReadingInput struct {
	PackageRevision      string               `json:"package_revision"`
	Identity             ProductIdentity      `json:"identity"`
	Panels               []packagelabel.Panel `json:"panels"`
	CompositionVersionID *string              `json:"composition_version_id,omitempty"`
}

type PackageReading struct {
	ID         string    `json:"id"`
	ProductID  string    `json:"product_id"`
	RecordedAt time.Time `json:"recorded_at"`
	PackageReadingInput
	Claims []packagelabel.Claim `json:"claims"`
}

const (
	maxPackageRevisionRunes = 100
	maxPackagePanels        = 6
	maxPackagePanelRunes    = 8_000
	maxPackageSourceRunes   = 2_048
)

func validPackageReadingText(value string, maxRunes int) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0) &&
		utf8.RuneCountInString(value) <= maxRunes && strings.TrimSpace(value) != ""
}

func validPackageReadingSource(source string) bool {
	return validProductNutrientSource(source) && utf8.RuneCountInString(source) <= maxPackageSourceRunes
}

func normalizePackageReading(input PackageReadingInput) (PackageReadingInput, error) {
	input.PackageRevision = strings.TrimSpace(input.PackageRevision)
	if !validPackageReadingText(input.PackageRevision, maxPackageRevisionRunes) {
		return PackageReadingInput{}, InvalidPackageReading{Field: "package_revision"}
	}
	identity, err := normalizeProductIdentity(&input.Identity)
	if err != nil {
		return PackageReadingInput{}, err
	}
	if identity.Variant == nil {
		return PackageReadingInput{}, ErrInvalidProductIdentity
	}
	input.Identity = *identity
	if len(input.Panels) < 1 || len(input.Panels) > maxPackagePanels {
		return PackageReadingInput{}, InvalidPackageReading{Field: "panels"}
	}
	input.Panels = slices.Clone(input.Panels)
	for index, panel := range input.Panels {
		switch {
		case panel.Side != "front" && panel.Side != "back" && panel.Side != "side":
			return PackageReadingInput{}, InvalidPackageReading{Field: "panels"}
		case !validPackageReadingText(panel.Text, maxPackagePanelRunes):
			return PackageReadingInput{}, InvalidPackageReading{Field: "panels"}
		case !validPackageReadingSource(panel.SourceURL):
			return PackageReadingInput{}, InvalidPackageReading{Field: "panels"}
		}
		if panel.ImageSHA256 != "" {
			if len(panel.ImageSHA256) != sha256.Size*2 {
				return PackageReadingInput{}, InvalidPackageReading{Field: "panels"}
			}
			if _, err := hex.DecodeString(panel.ImageSHA256); err != nil {
				return PackageReadingInput{}, InvalidPackageReading{Field: "panels"}
			}
			input.Panels[index].ImageSHA256 = strings.ToLower(panel.ImageSHA256)
		}
	}
	if input.CompositionVersionID != nil {
		id, valid := canonicalUUID(*input.CompositionVersionID)
		if !valid {
			return PackageReadingInput{}, InvalidPackageReading{Field: "composition_version_id"}
		}
		input.CompositionVersionID = &id
	}
	return input, nil
}

func matchesPackageIdentity(saved *ProductIdentity, input ProductIdentity) bool {
	if saved == nil || (saved.GTIN == "" && saved.Variant == nil) {
		return false
	}
	if saved.GTIN != "" && saved.GTIN != input.GTIN {
		return false
	}
	return saved.Variant == nil || *variantKey(saved.Variant) == *variantKey(input.Variant)
}

const packageReadingColumns = `id::text, product_id::text, recorded_at, package_revision,
	identity, panels, composition_version_id::text, claims`

func readPackageReading(row pgx.Row) (PackageReading, error) {
	var reading PackageReading
	err := row.Scan(&reading.ID, &reading.ProductID, &reading.RecordedAt, &reading.PackageRevision,
		&reading.Identity, &reading.Panels, &reading.CompositionVersionID, &reading.Claims)
	if errors.Is(err, pgx.ErrNoRows) {
		return PackageReading{}, ErrPackageReadingNotFound
	}
	if err != nil {
		return PackageReading{}, err
	}
	reading.RecordedAt = reading.RecordedAt.UTC()
	return reading, nil
}

const packageReadingByID = `SELECT ` + packageReadingColumns + ` FROM product_package_readings
	WHERE account_id=$1 AND product_id=$2 AND id=$3`

func (s *Store) PackageReading(ctx context.Context, account, productID, readingID string) (PackageReading, error) {
	productID, validProduct := canonicalUUID(productID)
	readingID, validReading := canonicalUUID(readingID)
	if !validProduct || !validReading {
		return PackageReading{}, ErrPackageReadingNotFound
	}
	return readPackageReading(s.db.QueryRow(ctx, packageReadingByID, account, productID, readingID))
}

func (s *Store) RecordPackageReading(ctx context.Context, account, operation, productID string, input PackageReadingInput) (PackageReading, error) {
	productID, valid := canonicalUUID(productID)
	if !valid {
		return PackageReading{}, ErrProductNotFound
	}
	input, err := normalizePackageReading(input)
	if err != nil {
		return PackageReading{}, err
	}
	intent := input
	intent.Identity.Variant = variantKey(input.Identity.Variant)
	serialized, err := json.Marshal(intent)
	if err != nil {
		return PackageReading{}, err
	}
	fingerprint := sha256.Sum256(append([]byte(productID+"\n"), serialized...))
	var reading PackageReading

	err = pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := lockAccountWrites(ctx, tx, account); err != nil {
			return err
		}
		previous, found, err := previousPackageReading(ctx, tx, account, operation, fingerprint)
		if err != nil || found {
			reading = previous
			return err
		}
		return savePackageReading(ctx, tx, account, operation, productID, input, fingerprint, nil, &reading)
	})
	if err != nil {
		return PackageReading{}, err
	}
	return reading, nil
}

// previousPackageReading returns the original receipt for an exact retry before
// checking current product or receipt links.
func previousPackageReading(ctx context.Context, tx pgx.Tx, account, operation string, fingerprint [sha256.Size]byte) (PackageReading, bool, error) {
	var productID, previousID string
	var previousFingerprint []byte
	err := tx.QueryRow(ctx, `SELECT product_id::text, id::text, fingerprint FROM product_package_readings
		WHERE account_id=$1 AND operation_id=$2`, account, operation).Scan(&productID, &previousID, &previousFingerprint)
	if errors.Is(err, pgx.ErrNoRows) {
		return PackageReading{}, false, nil
	}
	if err != nil {
		return PackageReading{}, false, err
	}
	if !bytes.Equal(previousFingerprint, fingerprint[:]) {
		return PackageReading{}, false, ErrOperationReuse
	}
	reading, err := readPackageReading(tx.QueryRow(ctx, packageReadingByID, account, productID, previousID))
	return reading, true, err
}

func savePackageReading(ctx context.Context, tx pgx.Tx, account, operation, productID string, input PackageReadingInput, fingerprint [sha256.Size]byte, readingID *string, reading *PackageReading) error {
	product, err := readProduct(tx.QueryRow(ctx, `SELECT id::text, name, identity FROM food_products
		WHERE account_id=$1 AND id=$2`, account, productID))
	if err != nil {
		return err
	}
	if !matchesPackageIdentity(product.Identity, input.Identity) {
		return ErrPackageIdentityMismatch
	}
	if product.Identity.Variant == nil {
		observed, consistent, err := knownPackageReadingVariant(ctx, tx, account, productID, input.Identity.GTIN)
		if err != nil {
			return err
		}
		if !consistent || observed != nil && *variantKey(observed) != *variantKey(input.Identity.Variant) {
			return ErrPackageIdentityMismatch
		}
	}
	if product.Identity.GTIN == "" && input.Identity.GTIN != "" {
		// A matching variant cannot override a barcode already owned by another card.
		var otherCard bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM food_products
			WHERE account_id=$1 AND identity->>'gtin'=$2 AND id<>$3)`,
			account, input.Identity.GTIN, productID).Scan(&otherCard); err != nil {
			return err
		}
		if otherCard {
			return ErrPackageIdentityMismatch
		}
	}
	if input.CompositionVersionID != nil {
		var exists bool
		err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM food_product_composition_versions
			WHERE account_id=$1 AND product_id=$2 AND id=$3 AND source_lot_id IS NULL)`, account, productID, *input.CompositionVersionID).Scan(&exists)
		if err != nil {
			return err
		}
		if !exists {
			return ErrProductCompositionNotFound
		}
	}
	claims := packagelabel.Extract(input.Panels)
	if claims == nil {
		claims = []packagelabel.Claim{}
	}
	*reading, err = readPackageReading(tx.QueryRow(ctx, `INSERT INTO product_package_readings
		(account_id,product_id,operation_id,fingerprint,package_revision,identity,panels,composition_version_id,claims,id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,COALESCE($10::uuid,gen_random_uuid())) RETURNING `+packageReadingColumns,
		account, productID, operation, fingerprint[:], input.PackageRevision, input.Identity, input.Panels, input.CompositionVersionID, claims, readingID))
	if err != nil {
		return err
	}
	if err := requeueNutrientSearch(ctx, tx, account, productID); err != nil {
		return err
	}
	if product.Identity.Variant != nil {
		return nil
	}
	return queueReceiptPackageEvidence(ctx, tx, account, productID, input.Identity.GTIN)
}
