CREATE TABLE accounts (
    id text PRIMARY KEY
);

CREATE TABLE meals (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id text NOT NULL REFERENCES accounts(id),
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 160),
    event_date date NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    grams integer NOT NULL CHECK (grams BETWEEN 1 AND 100000),
    protein_mg_per_100g integer CHECK (protein_mg_per_100g BETWEEN 0 AND 100000),
    revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
    UNIQUE (account_id, id)
);
CREATE INDEX meals_by_account_and_date ON meals (account_id, event_date);

CREATE TABLE meal_revisions (
    account_id text NOT NULL,
    meal_id uuid NOT NULL,
    revision bigint NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    snapshot jsonb NOT NULL,
    PRIMARY KEY (account_id, meal_id, revision),
    FOREIGN KEY (account_id, meal_id) REFERENCES meals (account_id, id)
);

CREATE TABLE meal_operations (
    account_id text NOT NULL REFERENCES accounts(id),
    operation_id text NOT NULL,
    fingerprint bytea NOT NULL,
    response jsonb NOT NULL,
    PRIMARY KEY (account_id, operation_id)
);
