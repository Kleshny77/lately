CREATE TABLE product_nutrient_search_source_attempts (
    search_id uuid NOT NULL REFERENCES product_nutrient_searches(id) ON DELETE CASCADE,
    source text NOT NULL CHECK (source <> ''),
    result jsonb NOT NULL CHECK (jsonb_typeof(result) = 'object' AND (result->>'source') IS NOT DISTINCT FROM source),
    automatic_retry_count smallint NOT NULL DEFAULT 0 CHECK (automatic_retry_count BETWEEN 0 AND 2),
    next_attempt_at timestamptz,
    PRIMARY KEY (search_id, source),
    CHECK (next_attempt_at IS NULL OR (automatic_retry_count > 0 AND COALESCE(result->>'status' = 'unavailable', false)))
);

INSERT INTO product_nutrient_search_source_attempts (search_id, source, result, automatic_retry_count, next_attempt_at)
SELECT id, external_result->>'source', external_result, automatic_retry_count, next_attempt_at
FROM product_nutrient_searches WHERE external_result IS NOT NULL;

ALTER TABLE product_nutrient_searches
    ADD COLUMN external_results jsonb CHECK (jsonb_typeof(external_results) = 'array'),
    DROP CONSTRAINT nutrient_search_retry_is_scheduled,
    DROP CONSTRAINT nutrient_search_found_has_evidence,
    DROP COLUMN automatic_retry_count,
    ADD CONSTRAINT nutrient_search_retry_is_scheduled CHECK (next_attempt_at IS NULL OR status <> 'queued'),
    ADD CONSTRAINT nutrient_search_found_has_evidence CHECK (
        (status = 'found') = (composition_version_id IS NOT NULL OR package_reading_id IS NOT NULL
            OR COALESCE(external_result->>'status' = 'found', false)
            OR COALESCE(external_results @> '[{"status":"found"}]'::jsonb, false))
    );
