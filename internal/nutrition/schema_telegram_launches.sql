CREATE TABLE telegram_launches (
    fingerprint bytea PRIMARY KEY CHECK (octet_length(fingerprint) = 32),
    expires_at timestamptz NOT NULL
);

CREATE INDEX telegram_launches_by_expiry ON telegram_launches (expires_at);
