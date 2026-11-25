CREATE TABLE food_product_composition_versions (
    account_id text NOT NULL,
    product_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    source_url text NOT NULL CHECK (
        source_url ~* '^https?://[^/?#@[:space:]]+([/?#]|$)' AND source_url !~ '[[:space:][:cntrl:]]'
    ),
    recorded_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    PRIMARY KEY (account_id, product_id, id),
    FOREIGN KEY (account_id, product_id) REFERENCES food_products (account_id, id)
);

ALTER TABLE food_product_nutrients
    ADD COLUMN composition_version_id uuid,
    ALTER COLUMN source_url DROP NOT NULL,
    ADD CONSTRAINT food_product_nutrient_source CHECK (
        (composition_version_id IS NULL) = (source_url IS NOT NULL)
    ),
    ADD FOREIGN KEY (account_id, product_id, composition_version_id)
        REFERENCES food_product_composition_versions (account_id, product_id, id);

CREATE UNIQUE INDEX food_product_nutrients_version_code_idx ON food_product_nutrients
    (account_id, product_id, composition_version_id, nutrient_code)
    WHERE composition_version_id IS NOT NULL;
