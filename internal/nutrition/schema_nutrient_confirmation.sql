ALTER TABLE food_product_nutrients
    DROP CONSTRAINT food_product_nutrient_source,
    ADD CONSTRAINT food_product_nutrient_source CHECK (composition_version_id IS NOT NULL OR source_url IS NOT NULL);

ALTER TABLE product_nutrient_search_source_attempts
    ADD COLUMN official_label boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT official_nutrient_attempt_is_found CHECK (
        NOT official_label OR (result->>'status') IS NOT DISTINCT FROM 'found'
    );
