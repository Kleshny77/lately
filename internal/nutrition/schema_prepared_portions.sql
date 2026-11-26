ALTER TABLE meals
    ALTER COLUMN grams DROP NOT NULL,
    ADD COLUMN prepared_batch_id uuid,
    ADD COLUMN prepared_fraction_numerator bigint,
    ADD COLUMN prepared_fraction_denominator bigint,
    ADD COLUMN prepared_protein_mg integer CHECK (prepared_protein_mg BETWEEN 0 AND 100000000),
    ADD FOREIGN KEY (account_id, prepared_batch_id) REFERENCES prepared_batches (account_id, id),
    ADD CONSTRAINT meal_portion_shape CHECK (
        (prepared_batch_id IS NULL AND prepared_fraction_numerator IS NULL
            AND prepared_fraction_denominator IS NULL AND prepared_protein_mg IS NULL AND grams IS NOT NULL)
        OR
        (prepared_batch_id IS NOT NULL AND prepared_fraction_denominator IS NOT NULL
            AND prepared_fraction_numerator IS NOT NULL
            AND prepared_fraction_denominator BETWEEN 1 AND 9007199254740991
            AND prepared_fraction_numerator BETWEEN 1 AND prepared_fraction_denominator
            AND protein_mg_per_100g IS NULL AND composition_version_id IS NULL)
    );
CREATE INDEX meals_active_prepared_batch ON meals (account_id, prepared_batch_id)
    WHERE deleted_at IS NULL AND prepared_batch_id IS NOT NULL;

ALTER TABLE prepared_batches
    ADD CHECK (remaining_denominator <= 9007199254740991);

CREATE INDEX food_product_compositions_latest
    ON food_product_composition_versions (account_id, product_id, recorded_at DESC, id DESC);
