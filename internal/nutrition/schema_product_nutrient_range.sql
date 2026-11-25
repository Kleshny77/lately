ALTER TABLE food_product_nutrients
    ADD COLUMN min_milli bigint,
    ADD COLUMN max_milli bigint,
    ADD CONSTRAINT food_product_nutrient_amount CHECK (
        (min_milli IS NULL AND max_milli IS NULL)
        OR (amount_milli IS NULL AND min_milli IS NOT NULL AND max_milli IS NOT NULL
            AND min_milli >= 0 AND max_milli >= min_milli)
    );
