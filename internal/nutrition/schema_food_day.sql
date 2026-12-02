CREATE TABLE food_day_settings (
    account_id text PRIMARY KEY REFERENCES accounts(id),
    time_zone text NOT NULL CHECK (length(time_zone) BETWEEN 1 AND 128),
    bedtime text CHECK (bedtime ~ '^([01][0-9]|2[0-3]):[0-5][0-9]$')
);

CREATE TABLE food_day_boundaries (
    account_id text NOT NULL REFERENCES accounts(id),
    food_date date NOT NULL,
    revision bigint NOT NULL CHECK (revision BETWEEN 1 AND 9007199254740991),
    starts_at timestamptz,
    time_zone text CHECK (length(time_zone) BETWEEN 1 AND 128),
    CHECK ((starts_at IS NULL) = (time_zone IS NULL)),
    PRIMARY KEY (account_id, food_date)
);

CREATE INDEX meals_active_by_consumption_time ON meals (account_id, consumed_at)
    WHERE deleted_at IS NULL AND consumed_at IS NOT NULL;
