CREATE TABLE IF NOT EXISTS diary_entries (
    account_id text NOT NULL REFERENCES accounts(id),
    id uuid NOT NULL,
    entry_date date NOT NULL CHECK (entry_date BETWEEN DATE '0001-01-01' AND DATE '9999-12-31'),
    transcript text NOT NULL,
    events text[] NOT NULL CHECK (array_position(events, NULL) IS NULL),
    PRIMARY KEY (account_id, id)
);

CREATE INDEX IF NOT EXISTS diary_entries_by_account_date_id
    ON diary_entries (account_id, entry_date, id);
