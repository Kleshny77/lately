CREATE TABLE IF NOT EXISTS health_weight_sync (
    account_id text PRIMARY KEY REFERENCES accounts(id),
    source_id uuid,
    enabled boolean NOT NULL DEFAULT false,
    revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
    last_synced_at timestamptz,
    last_operation_hash bytea CHECK (octet_length(last_operation_hash) = 32),
    CHECK (NOT enabled OR source_id IS NOT NULL)
);

CREATE TABLE IF NOT EXISTS health_weight_measurements (
    account_id text NOT NULL REFERENCES health_weight_sync(account_id),
    id uuid NOT NULL,
    measured_at timestamptz,
    kilograms double precision CHECK (
        kilograms > 0 AND kilograms < 'Infinity'::double precision
    ),
    CHECK ((measured_at IS NULL) = (kilograms IS NULL)),
    PRIMARY KEY (account_id, id)
);

CREATE INDEX IF NOT EXISTS health_weight_measurements_by_time
    ON health_weight_measurements (account_id, measured_at DESC, id)
    WHERE measured_at IS NOT NULL;
