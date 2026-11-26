ALTER TABLE meals
    ADD COLUMN household_portion jsonb CHECK (jsonb_typeof(household_portion) = 'object'),
    DROP CONSTRAINT meal_portion_shape,
    ADD CONSTRAINT meal_portion_shape CHECK (
        (prepared_batch_id IS NULL AND prepared_fraction_numerator IS NULL
            AND prepared_fraction_denominator IS NULL AND prepared_protein_mg IS NULL
            AND ((household_portion IS NULL AND grams IS NOT NULL)
                OR (household_portion IS NOT NULL AND grams IS NULL)))
        OR
        (prepared_batch_id IS NOT NULL AND prepared_fraction_denominator IS NOT NULL
            AND prepared_fraction_numerator IS NOT NULL
            AND prepared_fraction_denominator BETWEEN 1 AND 9007199254740991
            AND prepared_fraction_numerator BETWEEN 1 AND prepared_fraction_denominator
            AND protein_mg_per_100g IS NULL AND composition_version_id IS NULL AND household_portion IS NULL)
    );
