CREATE TABLE IF NOT EXISTS alice_grants (
    account_id text NOT NULL REFERENCES accounts(id),
    issuer text NOT NULL,
    client_id text NOT NULL,
    resource text NOT NULL,
    skill_id text NOT NULL,
    enabled boolean NOT NULL,
    PRIMARY KEY (account_id, issuer, client_id, resource, skill_id)
);
