CREATE TABLE IF NOT EXISTS alice_grants (
    account_id text NOT NULL REFERENCES accounts(id),
    issuer text NOT NULL,
    client_id text NOT NULL,
    resource text NOT NULL,
    skill_id text NOT NULL,
    enabled boolean NOT NULL,
    PRIMARY KEY (account_id, issuer, client_id, resource, skill_id)
);

CREATE TABLE IF NOT EXISTS alice_habit_receipts (
    account_id text NOT NULL REFERENCES accounts(id),
    request_key bytea NOT NULL CHECK (octet_length(request_key) = 32),
    fingerprint bytea NOT NULL CHECK (octet_length(fingerprint) = 32),
    habit_name text NOT NULL,
    completed_on date NOT NULL,
    PRIMARY KEY (account_id, request_key)
);
