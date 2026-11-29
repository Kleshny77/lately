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

CREATE TABLE IF NOT EXISTS diary_entry_clarifications (
    account_id text NOT NULL,
    clarification_id uuid NOT NULL,
    entry_id uuid NOT NULL,
    event text NOT NULL,
    position bigint GENERATED ALWAYS AS IDENTITY,
    PRIMARY KEY (account_id, clarification_id),
    UNIQUE (account_id, entry_id, position),
    FOREIGN KEY (account_id, entry_id) REFERENCES diary_entries(account_id, id)
);

CREATE TABLE IF NOT EXISTS diary_day_titles (
    account_id text NOT NULL REFERENCES accounts(id),
    entry_date date NOT NULL CHECK (entry_date BETWEEN DATE '0001-01-01' AND DATE '9999-12-31'),
    revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
    title text,
    source text CHECK (source IN ('manual', 'automatic')),
    CHECK ((title IS NULL) = (source IS NULL)),
    PRIMARY KEY (account_id, entry_date)
);
