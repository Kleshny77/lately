CREATE TABLE food_day_nights (
    account_id text NOT NULL REFERENCES accounts(id),
    food_date date NOT NULL,
    revision bigint NOT NULL CHECK (revision BETWEEN 1 AND 9007199254740991),
    starts_at timestamptz,
    wakes_at timestamptz,
    time_zone text,
    PRIMARY KEY (account_id, food_date),
    CHECK (
        (starts_at IS NULL AND wakes_at IS NULL AND time_zone IS NULL)
        OR
        (starts_at IS NOT NULL AND wakes_at IS NOT NULL AND time_zone IS NOT NULL
            AND starts_at < wakes_at AND char_length(time_zone) BETWEEN 1 AND 128)
    )
);
