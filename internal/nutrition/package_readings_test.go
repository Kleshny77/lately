package nutrition

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"lately/internal/packagelabel"
)

const sampleBarcode = "4006381333931"

func testPackageIdentity() ProductIdentity {
	return ProductIdentity{GTIN: sampleBarcode, Variant: &ProductVariant{
		Brand: "Тестовая марка", Name: "Какао", PackageQuantityMilli: 300_000, PackageUnit: "g",
	}}
}

func createReadingTestProduct(t *testing.T, f *inventoryFixture, account string, identity *ProductIdentity) Product {
	t.Helper()
	product, err := f.store.CreateProductCard(t.Context(), account, CreateProduct{Name: "Тестовый продукт", Identity: identity})
	if err != nil {
		t.Fatal(err)
	}
	return product
}

func testPackageReading() PackageReadingInput {
	return PackageReadingInput{
		PackageRevision: "Ревизия 1",
		Identity:        testPackageIdentity(),
		Panels: []packagelabel.Panel{
			{Side: "front", SourceURL: "https://example.test/label/front", Text: "  Какао 300 г\r\n", ImageSHA256: strings.Repeat("Ab", 32)},
			{Side: "back", SourceURL: "https://example.test/label/back", Text: "  На 100 г\nБелки: 12 г\n  "},
		},
	}
}

func TestPackageReadingKeepsEvidenceAndOriginalReplay(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	foreign := createReadingTestProduct(t, f, "other-owner", &identity)
	otherProduct := createReadingTestProduct(t, f, inventoryOwner, &ProductIdentity{Variant: identity.Variant})
	composition := prepareProteinComposition(t, f, product, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(7500)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	if _, err := f.store.Create(ctx, inventoryOwner, "log-by-version", CreateMeal{
		Name: "Тестовый приём", Grams: 100, Date: testPreparedDate, CompositionVersionID: &composition.ID,
	}); err != nil {
		t.Fatal(err)
	}
	before := snapshotRecoveryRehearsal(t, f.pool)
	input := testPackageReading()
	input.CompositionVersionID = new(strings.ToUpper(composition.ID))
	input.PackageRevision = "  Ревизия 1  "
	first, err := f.store.RecordPackageReading(ctx, inventoryOwner, "read-package", strings.ToUpper(product.ID), input)
	if err != nil || first.ID == "" || first.ProductID != product.ID || first.RecordedAt.IsZero() || first.PackageRevision != "Ревизия 1" ||
		first.CompositionVersionID == nil || *first.CompositionVersionID != composition.ID || len(first.Panels) != 2 ||
		first.Panels[0].ImageSHA256 != strings.Repeat("ab", 32) || first.Panels[0].Text != input.Panels[0].Text ||
		first.Panels[1].Text != input.Panels[1].Text || first.Panels[1].SourceURL != input.Panels[1].SourceURL {
		t.Fatalf("reading did not preserve and normalize evidence correctly: %+v: %v", first, err)
	}
	claims := packagelabel.Extract(first.Panels)
	if len(claims) == 0 || !reflect.DeepEqual(first.Claims, claims) {
		t.Fatalf("packaging claims = %+v, want %+v", first.Claims, claims)
	}
	read, err := f.store.PackageReading(ctx, inventoryOwner, strings.ToUpper(product.ID), strings.ToUpper(first.ID))
	if err != nil || !reflect.DeepEqual(read, first) {
		t.Fatalf("reading GET = %+v, want %+v: %v", read, first, err)
	}
	normalized := testPackageReading()
	normalized.CompositionVersionID = &composition.ID
	normalized.Identity.GTIN = "0" + sampleBarcode
	normalized.Identity.Variant.Name = " КАКАО "
	normalized.Identity.Variant.Brand = strings.ToUpper(normalized.Identity.Variant.Brand)
	normalized.Panels[0].ImageSHA256 = strings.Repeat("ab", 32)
	replay, err := f.store.RecordPackageReading(ctx, inventoryOwner, "read-package", product.ID, normalized)
	if err != nil || !reflect.DeepEqual(replay, first) {
		t.Fatalf("normalized replay lost the original response: %+v: %v", replay, err)
	}
	normalized.Panels[1].Text += " "
	if _, err := f.store.RecordPackageReading(ctx, inventoryOwner, "read-package", product.ID, normalized); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("source OCR text was not part of idempotency: %v", err)
	}
	if _, err := f.store.RecordPackageReading(ctx, inventoryOwner, "read-package", otherProduct.ID, input); !errors.Is(err, ErrOperationReuse) {
		t.Fatalf("product ID was not part of idempotency: %v", err)
	}

	next := testPackageReading()
	next.PackageRevision = "Ревизия 2"
	next.Panels = []packagelabel.Panel{{Side: "side", SourceURL: "http://example.test/storage", Text: "Хранить в сухом месте."}}
	second, err := f.store.RecordPackageReading(ctx, inventoryOwner, "other-revision", product.ID, next)
	if err != nil || second.ID == first.ID || second.PackageRevision != next.PackageRevision || second.Claims == nil || len(second.Claims) != 0 {
		t.Fatalf("second revision or empty extraction = %+v: %v", second, err)
	}
	serialized, err := json.Marshal(second)
	if err != nil || !strings.Contains(string(serialized), `"claims":[]`) {
		t.Fatalf("claims from a reading with no extraction must serialize as an empty array: %s: %v", serialized, err)
	}
	if saved, err := f.store.PackageReading(ctx, inventoryOwner, product.ID, second.ID); err != nil || !reflect.DeepEqual(saved, second) {
		t.Fatalf("empty extraction was not persisted: %+v: %v", saved, err)
	}
	own, err := f.store.RecordPackageReading(ctx, "other-owner", "read-package", foreign.ID, next)
	if err != nil || own.ID == first.ID {
		t.Fatalf("another owner is blocked by an unrelated key: %+v: %v", own, err)
	}
	for _, query := range []struct {
		account, product, reading string
	}{
		{"other-owner", foreign.ID, first.ID},
		{"other-owner", product.ID, first.ID},
		{inventoryOwner, otherProduct.ID, first.ID},
		{inventoryOwner, product.ID, own.ID},
		{inventoryOwner, product.ID, "ac287016-4f2b-4b15-8b44-80394af36c33"},
		{inventoryOwner, product.ID, "bad-id"},
	} {
		if _, err := f.store.PackageReading(ctx, query.account, query.product, query.reading); !errors.Is(err, ErrPackageReadingNotFound) {
			t.Fatalf("out-of-scope reading is visible (%s,%s): %v", query.account, query.product, err)
		}
	}
	expectRecoverySnapshot(t, before, snapshotRecoveryRehearsal(t, f.pool))
	var count int
	if err := f.pool.QueryRow(ctx, "SELECT count(*) FROM product_package_readings").Scan(&count); err != nil || count != 3 {
		t.Fatalf("readings after retries = %d, want three: %v", count, err)
	}
}

func TestPackageReadingChecksKnownIdentityAndComposition(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	foreign := createReadingTestProduct(t, f, "other-owner", &identity)
	unknownIdentity := createReadingTestProduct(t, f, inventoryOwner, nil)
	gtinOnly := createReadingTestProduct(t, f, inventoryOwner, &ProductIdentity{GTIN: "5901234123457"})
	variantOnly := createReadingTestProduct(t, f, inventoryOwner, &ProductIdentity{Variant: identity.Variant})
	otherComposition := prepareProteinComposition(t, f, variantOnly, ProductNutrientInput{
		NutrientCode: "protein", AmountMilli: new(int64(7500)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g",
	})
	foreignComposition, err := f.store.RecordProductComposition(ctx, "other-owner", foreign.ID, ProductCompositionInput{
		SourceURL: "https://example.test/label", Nutrients: []ProductNutrientInput{
			{NutrientCode: "protein", AmountMilli: new(int64(12000)), Unit: "g", BasisMilli: 100_000, BasisUnit: "g"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	input := testPackageReading()
	mismatchedVariant := testPackageReading()
	mismatchedVariant.Identity.Variant.PackageQuantityMilli++
	mismatchedGTIN := testPackageReading()
	mismatchedGTIN.Identity.GTIN = "5901234123457"
	missingGTIN := testPackageReading()
	missingGTIN.Identity.GTIN = ""
	missingVariant := testPackageReading()
	missingVariant.Identity.Variant = nil

	wrongProductComposition := testPackageReading()
	wrongProductComposition.CompositionVersionID = &otherComposition.ID
	wrongAccountComposition := testPackageReading()
	wrongAccountComposition.CompositionVersionID = &foreignComposition.ID
	missingComposition := testPackageReading()
	missingComposition.CompositionVersionID = new("ac287016-4f2b-4b15-8b44-80394af36c33")
	for _, test := range []struct {
		product string
		input   PackageReadingInput
		want    error
	}{
		{product.ID, mismatchedVariant, ErrPackageIdentityMismatch},
		{product.ID, mismatchedGTIN, ErrPackageIdentityMismatch},
		{product.ID, missingGTIN, ErrPackageIdentityMismatch},
		{product.ID, missingVariant, ErrInvalidProductIdentity},
		{unknownIdentity.ID, input, ErrPackageIdentityMismatch},
		{gtinOnly.ID, input, ErrPackageIdentityMismatch},
		{gtinOnly.ID, missingGTIN, ErrPackageIdentityMismatch},
		{variantOnly.ID, mismatchedVariant, ErrPackageIdentityMismatch},
		{foreign.ID, input, ErrProductNotFound},
		{"ac287016-4f2b-4b15-8b44-80394af36c33", input, ErrProductNotFound},
		{product.ID, wrongProductComposition, ErrProductCompositionNotFound},
		{product.ID, wrongAccountComposition, ErrProductCompositionNotFound},
		{product.ID, missingComposition, ErrProductCompositionNotFound},
	} {
		if reading, err := f.store.RecordPackageReading(ctx, inventoryOwner, "no-record-if-invalid", test.product, test.input); reading.ID != "" ||
			!errors.Is(err, test.want) {
			t.Fatalf("invalid package for %s: %+v: got %v, want %v", test.product, reading, err, test.want)
		}
	}
	var count int
	if err := f.pool.QueryRow(ctx, "SELECT count(*) FROM product_package_readings").Scan(&count); err != nil || count != 0 {
		t.Fatalf("invalid package requests wrote %d readings: %v", count, err)
	}
	reading, err := f.store.RecordPackageReading(ctx, inventoryOwner, "corrected-gtin-reading", gtinOnly.ID, mismatchedGTIN)
	if err != nil || reading.Identity.Variant == nil || reading.Identity.GTIN != gtinOnly.Identity.GTIN {
		t.Fatalf("GTIN-only card with verified barcode = %+v: %v", reading, err)
	}
	if saved, err := f.store.Product(ctx, inventoryOwner, gtinOnly.ID); err != nil || !reflect.DeepEqual(saved, gtinOnly) {
		t.Fatalf("package reading altered the existing GTIN-only product: %+v: %v", saved, err)
	}
	if reading, err := f.store.RecordPackageReading(ctx, inventoryOwner, "corrected-variant-reading", variantOnly.ID, missingGTIN); err != nil ||
		reading.Identity.Variant == nil || reading.Identity.GTIN != "" {
		t.Fatalf("variant-only card = %+v: %v", reading, err)
	}
}

func TestNormalizePackageReadingValidatesBoundariesWithoutDiscardingText(t *testing.T) {
	valid := testPackageReading()
	valid.PackageRevision = " " + strings.Repeat("я", maxPackageRevisionRunes) + " "
	valid.Panels[0].Text = " \r\n" + strings.Repeat("я", maxPackagePanelRunes-4) + " "
	valid.Panels[0].SourceURL = "https://example.test/" + strings.Repeat("x", maxPackageSourceRunes-len("https://example.test/"))
	got, err := normalizePackageReading(valid)
	if err != nil || got.PackageRevision != strings.TrimSpace(valid.PackageRevision) || got.Panels[0].Text != valid.Panels[0].Text ||
		got.Panels[0].SourceURL != valid.Panels[0].SourceURL || got.Panels[0].ImageSHA256 != strings.Repeat("ab", 32) ||
		valid.Panels[0].ImageSHA256 != strings.Repeat("Ab", 32) {
		t.Fatalf("valid Unicode or raw evidence boundaries changed: length %d: %v", len(got.Panels), err)
	}
	for _, test := range []struct {
		name, field string
		alter       func(*PackageReadingInput)
	}{
		{"empty revision", "package_revision", func(input *PackageReadingInput) { input.PackageRevision = "  " }},
		{"long revision", "package_revision", func(input *PackageReadingInput) { input.PackageRevision = strings.Repeat("я", 101) }},
		{"NUL revision", "package_revision", func(input *PackageReadingInput) { input.PackageRevision = "r\x00" }},
		{"no panels", "panels", func(input *PackageReadingInput) { input.Panels = nil }},
		{"many panels", "panels", func(input *PackageReadingInput) { input.Panels = make([]packagelabel.Panel, 7) }},
		{"invalid side", "panels", func(input *PackageReadingInput) { input.Panels[0].Side = "inside" }},
		{"only spaces", "panels", func(input *PackageReadingInput) { input.Panels[0].Text = " \r\n " }},
		{"invalid utf8", "panels", func(input *PackageReadingInput) { input.Panels[0].Text = string([]byte{0xff}) }},
		{"long text", "panels", func(input *PackageReadingInput) { input.Panels[0].Text = strings.Repeat("я", 8001) }},
		{"NUL in OCR", "panels", func(input *PackageReadingInput) { input.Panels[0].Text = "Белки\x00: 1г" }},
		{"relative URL", "panels", func(input *PackageReadingInput) { input.Panels[0].SourceURL = "/images/front" }},
		{"credentials in URL", "panels", func(input *PackageReadingInput) { input.Panels[0].SourceURL = "https://user@example.test/photo" }},
		{"non-web URL", "panels", func(input *PackageReadingInput) { input.Panels[0].SourceURL = "file:///test/photo" }},
		{"long URL", "panels", func(input *PackageReadingInput) {
			input.Panels[0].SourceURL = "https://example.test/" + strings.Repeat("x", 2048)
		}},
		{"short digest", "panels", func(input *PackageReadingInput) { input.Panels[0].ImageSHA256 = strings.Repeat("a", 63) }},
		{"non-hex digest", "panels", func(input *PackageReadingInput) { input.Panels[0].ImageSHA256 = strings.Repeat("z", 64) }},
		{"bad composition id", "composition_version_id", func(input *PackageReadingInput) { input.CompositionVersionID = new("bad") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := testPackageReading()
			test.alter(&input)
			if _, err := normalizePackageReading(input); !errors.Is(err, InvalidPackageReading{Field: test.field}) {
				t.Fatalf("invalid field %s accepted: %v", test.field, err)
			}
		})
	}
}

func TestConcurrentPackageReadingReplaysOneRecord(t *testing.T) {
	f := openInventoryFixture(t)
	ctx := t.Context()
	identity := testPackageIdentity()
	product := createReadingTestProduct(t, f, inventoryOwner, &identity)
	type result struct {
		reading PackageReading
		err     error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			reading, err := f.store.RecordPackageReading(ctx, inventoryOwner, "same-key", product.ID, testPackageReading())
			results <- result{reading, err}
		}()
	}
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.reading.ID == "" || !reflect.DeepEqual(first.reading, second.reading) {
		t.Fatalf("concurrent readings = %+v and %+v", first, second)
	}
	var count int
	if err := f.pool.QueryRow(ctx, "SELECT count(*) FROM product_package_readings").Scan(&count); err != nil || count != 1 {
		t.Fatalf("concurrent reading count = %d: %v", count, err)
	}
}
