CREATE TABLE food_products (
    account_id text NOT NULL REFERENCES accounts(id),
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 160),
    PRIMARY KEY (account_id, id)
);

CREATE TABLE food_product_nutrients (
    account_id text NOT NULL,
    product_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    nutrient_code text NOT NULL CHECK (nutrient_code COLLATE "C" ~ '^[a-z][a-z0-9_]{0,63}$'),
    amount_milli bigint CHECK (amount_milli >= 0),
    unit text NOT NULL CHECK (unit IN ('g', 'mg', 'ug', 'kcal', 'kj')),
    basis_milli bigint NOT NULL CHECK (basis_milli > 0),
    basis_unit text NOT NULL CHECK (basis_unit IN ('g', 'ml', 'piece', 'serving')),
    source_url text NOT NULL CHECK (
        source_url ~* '^https?://[^/?#@[:space:]]+([/?#]|$)' AND source_url !~ '[[:space:][:cntrl:]]'
    ),
    recorded_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    PRIMARY KEY (account_id, product_id, id),
    FOREIGN KEY (account_id, product_id) REFERENCES food_products (account_id, id)
);
