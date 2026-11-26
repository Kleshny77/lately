CREATE TABLE product_package_readings (
    account_id text NOT NULL,
    product_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    operation_id text NOT NULL,
    fingerprint bytea NOT NULL CHECK (octet_length(fingerprint) = 32),
    package_revision text NOT NULL CHECK (char_length(package_revision) BETWEEN 1 AND 100),
    identity jsonb NOT NULL CHECK (jsonb_typeof(identity) = 'object'
        AND identity ? 'variant' AND jsonb_typeof(identity->'variant') = 'object'),
    panels jsonb NOT NULL CHECK (jsonb_typeof(panels) = 'array' AND jsonb_array_length(panels) BETWEEN 1 AND 6),
    composition_version_id uuid,
    claims jsonb NOT NULL CHECK (jsonb_typeof(claims) = 'array'),
    recorded_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    PRIMARY KEY (account_id, product_id, id),
    UNIQUE (account_id, operation_id),
    FOREIGN KEY (account_id, product_id) REFERENCES food_products (account_id, id),
    FOREIGN KEY (account_id, product_id, composition_version_id)
        REFERENCES food_product_composition_versions (account_id, product_id, id)
);
