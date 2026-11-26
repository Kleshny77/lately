ALTER TABLE product_nutrient_searches
    ADD COLUMN automatic_retry_count smallint NOT NULL DEFAULT 0 CHECK (automatic_retry_count BETWEEN 0 AND 2),
    ADD COLUMN next_attempt_at timestamptz,
    ADD COLUMN missing_nutrient_codes text[],
    DROP CONSTRAINT nutrient_search_claim_is_complete,
    ADD CONSTRAINT nutrient_search_claim_is_complete CHECK (
        (claim_token IS NULL AND claim_until IS NULL)
        OR (claim_token IS NOT NULL AND claim_until IS NOT NULL
            AND (status = 'queued' OR next_attempt_at IS NOT NULL))
    ),
    ADD CONSTRAINT nutrient_search_retry_is_scheduled CHECK (
        next_attempt_at IS NULL
        OR (automatic_retry_count > 0 AND status <> 'queued'
            AND COALESCE(external_result->>'status' = 'unavailable', false))
    );

CREATE INDEX product_nutrient_search_retry_queue
    ON product_nutrient_searches (next_attempt_at)
    WHERE next_attempt_at IS NOT NULL;
