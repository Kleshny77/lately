CREATE TABLE inventory_counts (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id text NOT NULL REFERENCES accounts(id),
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 160),
    name_key text COLLATE "C" NOT NULL CHECK (name_key <> ''),
    quantity_milli bigint NOT NULL CHECK (quantity_milli >= 0),
    quantity_unit text NOT NULL CHECK (quantity_unit IN ('piece', 'g', 'ml')),
    counted_at timestamptz NOT NULL,
    UNIQUE (account_id, name_key, quantity_unit, counted_at)
);
