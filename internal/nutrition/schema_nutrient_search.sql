CREATE TABLE product_nutrient_searches (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id text NOT NULL,
    product_id uuid NOT NULL,
    status text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'found', 'no_local_evidence')),
    priority boolean NOT NULL DEFAULT false,
    queued_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    composition_version_id uuid,
    package_reading_id uuid,
    UNIQUE (account_id, product_id),
    CHECK ((status = 'found') = (composition_version_id IS NOT NULL OR package_reading_id IS NOT NULL)),
    FOREIGN KEY (account_id, product_id) REFERENCES food_products (account_id, id),
    FOREIGN KEY (account_id, product_id, composition_version_id)
        REFERENCES food_product_composition_versions (account_id, product_id, id),
    FOREIGN KEY (account_id, product_id, package_reading_id)
        REFERENCES product_package_readings (account_id, product_id, id)
);

CREATE INDEX product_nutrient_search_queue
    ON product_nutrient_searches (priority DESC, queued_at, id)
    WHERE status = 'queued';
CREATE INDEX product_package_readings_latest
    ON product_package_readings (account_id, product_id, recorded_at DESC, id DESC);
