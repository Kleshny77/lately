CREATE TABLE prepared_batches (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id text NOT NULL REFERENCES accounts(id),
    operation_id text NOT NULL,
    fingerprint bytea NOT NULL CHECK (octet_length(fingerprint) = 32),
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 160),
    yield_grams integer CHECK (yield_grams BETWEEN 1 AND 100000),
    prepared_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    remaining_numerator bigint NOT NULL DEFAULT 1,
    remaining_denominator bigint NOT NULL DEFAULT 1,
    CHECK (remaining_denominator > 0 AND remaining_numerator BETWEEN 0 AND remaining_denominator),
    UNIQUE (account_id, id),
    UNIQUE (account_id, operation_id)
);

CREATE TABLE prepared_batch_ingredients (
    account_id text NOT NULL,
    batch_id uuid NOT NULL,
    position integer NOT NULL CHECK (position BETWEEN 1 AND 100),
    lot_id uuid NOT NULL,
    quantity_milli bigint NOT NULL CHECK (quantity_milli > 0),
    quantity_unit text NOT NULL CHECK (quantity_unit IN ('piece', 'g', 'ml')),
    PRIMARY KEY (account_id, batch_id, position),
    UNIQUE (account_id, batch_id, lot_id),
    FOREIGN KEY (account_id, batch_id) REFERENCES prepared_batches (account_id, id),
    FOREIGN KEY (account_id, lot_id) REFERENCES inventory_lots (account_id, id)
);
CREATE INDEX prepared_batch_ingredients_by_lot ON prepared_batch_ingredients (account_id, lot_id);
