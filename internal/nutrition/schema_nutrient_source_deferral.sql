-- A local provider-wide pause can defer the first lookup without spending a retry.
ALTER TABLE product_nutrient_search_source_attempts
    DROP CONSTRAINT product_nutrient_search_source_attempts_check1,
    ADD CONSTRAINT nutrient_source_retry_is_unavailable CHECK (
        next_attempt_at IS NULL OR COALESCE(result->>'status' = 'unavailable', false)
    );
