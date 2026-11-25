CREATE TABLE mcp_grants (
    issuer text NOT NULL,
    client_id text NOT NULL,
    subject text NOT NULL,
    account_id text NOT NULL REFERENCES accounts(id),
    resource text NOT NULL,
    can_read boolean NOT NULL,
    can_write boolean NOT NULL,
    issued_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    revoked_at timestamptz,
    PRIMARY KEY (issuer, client_id),
    FOREIGN KEY (issuer, subject) REFERENCES account_identities (issuer, subject),
    CHECK (can_read OR can_write)
);
