CREATE TABLE IF NOT EXISTS wellbeing_entries (
    account_id text NOT NULL REFERENCES accounts(id),
    id uuid NOT NULL,
    entry_date date NOT NULL CHECK (entry_date BETWEEN DATE '0001-01-01' AND DATE '9999-12-31'),
    mood smallint CHECK (mood BETWEEN 1 AND 10),
    energy smallint CHECK (energy BETWEEN 1 AND 10),
    position bigint GENERATED ALWAYS AS IDENTITY CHECK (position > 0),
    CHECK (mood IS NOT NULL OR energy IS NOT NULL),
    PRIMARY KEY (account_id, id)
);

CREATE UNIQUE INDEX IF NOT EXISTS wellbeing_entries_by_account_date_position
    ON wellbeing_entries (account_id, entry_date, position);
