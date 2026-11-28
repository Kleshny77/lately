CREATE TABLE IF NOT EXISTS habits (
    account_id text NOT NULL REFERENCES accounts(id),
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 160),
    PRIMARY KEY (account_id, id)
);

CREATE TABLE IF NOT EXISTS habit_daily_goals (
    account_id text NOT NULL,
    habit_id uuid NOT NULL,
    effective_date date NOT NULL CHECK (effective_date BETWEEN DATE '0001-01-01' AND DATE '9999-12-31'),
    times_per_day bigint CHECK (times_per_day > 0),
    PRIMARY KEY (account_id, habit_id, effective_date),
    FOREIGN KEY (account_id, habit_id) REFERENCES habits(account_id, id)
);
