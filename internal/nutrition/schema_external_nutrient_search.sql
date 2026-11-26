ALTER TABLE product_nutrient_searches
    ADD COLUMN external_result jsonb CHECK (jsonb_typeof(external_result) = 'object'),
    ADD COLUMN claim_token uuid,
    ADD COLUMN claim_until timestamptz,
    DROP CONSTRAINT product_nutrient_searches_check,
    ADD CONSTRAINT nutrient_search_found_has_evidence CHECK (
        (status = 'found') = (composition_version_id IS NOT NULL OR package_reading_id IS NOT NULL
            OR COALESCE(external_result->>'status' = 'found', false))
    ),
    ADD CONSTRAINT nutrient_search_claim_is_complete CHECK (
        (claim_token IS NULL AND claim_until IS NULL)
        OR (claim_token IS NOT NULL AND claim_until IS NOT NULL AND status = 'queued')
    );
