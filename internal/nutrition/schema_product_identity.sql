ALTER TABLE food_products ADD COLUMN identity jsonb, ADD COLUMN variant_key jsonb;

CREATE UNIQUE INDEX food_products_account_gtin_idx
    ON food_products (account_id, (identity->>'gtin'))
    WHERE (identity->>'gtin') IS NOT NULL;

CREATE INDEX food_products_account_variant_idx
    ON food_products (account_id, variant_key)
    WHERE variant_key IS NOT NULL;

ALTER TABLE food_receipt_items ADD COLUMN identity jsonb, ADD COLUMN product_id uuid,
    ADD FOREIGN KEY (account_id, product_id) REFERENCES food_products (account_id, id);
