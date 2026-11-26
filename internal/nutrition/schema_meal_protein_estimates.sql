ALTER TABLE meals
    ADD COLUMN product_id uuid,
    ADD COLUMN protein_estimate_mg_per_100g integer CHECK (protein_estimate_mg_per_100g BETWEEN 0 AND 100000),
    ADD COLUMN protein_estimate_source_url text CHECK (
        char_length(protein_estimate_source_url) BETWEEN 1 AND 2048
        AND protein_estimate_source_url ~* '^https?://[^/?#@[:space:]]+([/?#]|$)'
        AND protein_estimate_source_url !~ '[[:space:][:cntrl:]]'
    ),
    ADD FOREIGN KEY (account_id, product_id) REFERENCES food_products (account_id, id),
    ADD FOREIGN KEY (account_id, product_id, composition_version_id)
        REFERENCES food_product_composition_versions (account_id, product_id, id),
    ADD CONSTRAINT meal_protein_estimate_complete CHECK (
        (protein_estimate_mg_per_100g IS NULL) = (protein_estimate_source_url IS NULL)
    ),
    ADD CONSTRAINT meal_product_protein_source CHECK (
        (product_id IS NULL AND protein_estimate_mg_per_100g IS NULL)
        OR (product_id IS NOT NULL AND prepared_batch_id IS NULL
            AND ((composition_version_id IS NULL AND protein_mg_per_100g IS NULL)
                OR (composition_version_id IS NOT NULL AND protein_mg_per_100g IS NOT NULL
                    AND protein_estimate_mg_per_100g IS NULL)))
    );

CREATE INDEX meals_awaiting_product_protein
    ON meals (account_id, product_id, id)
    WHERE deleted_at IS NULL AND product_id IS NOT NULL AND composition_version_id IS NULL;

CREATE TABLE product_composition_confirmations (
    account_id text NOT NULL,
    operation_id text NOT NULL,
    fingerprint bytea NOT NULL CHECK (octet_length(fingerprint) = 32),
    product_id uuid NOT NULL,
    composition_version_id uuid NOT NULL,
    PRIMARY KEY (account_id, operation_id),
    FOREIGN KEY (account_id, product_id, composition_version_id)
        REFERENCES food_product_composition_versions (account_id, product_id, id)
);
