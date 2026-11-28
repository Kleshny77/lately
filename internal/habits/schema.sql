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

CREATE TABLE IF NOT EXISTS habit_completions (
    account_id text NOT NULL,
    habit_id uuid NOT NULL,
    completion_id uuid NOT NULL,
    completed_on date NOT NULL CHECK (completed_on BETWEEN DATE '0001-01-01' AND DATE '9999-12-31'),
    PRIMARY KEY (account_id, habit_id, completion_id),
    FOREIGN KEY (account_id, habit_id) REFERENCES habits(account_id, id)
);

CREATE INDEX IF NOT EXISTS habit_completions_by_day ON habit_completions (account_id, habit_id, completed_on);

ALTER TABLE habits ADD COLUMN IF NOT EXISTS compound_from date
    CHECK (compound_from BETWEEN DATE '0001-01-01' AND DATE '9999-12-31');

CREATE TABLE IF NOT EXISTS habit_parts (
    account_id text NOT NULL,
    habit_id uuid NOT NULL,
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    position integer NOT NULL CHECK (position > 0),
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 160),
    PRIMARY KEY (account_id, habit_id, id),
    UNIQUE (account_id, habit_id, position),
    UNIQUE (account_id, habit_id, name),
    FOREIGN KEY (account_id, habit_id) REFERENCES habits(account_id, id)
);

CREATE TABLE IF NOT EXISTS habit_part_completions (
    account_id text NOT NULL,
    habit_id uuid NOT NULL,
    part_id uuid NOT NULL,
    completed_on date NOT NULL CHECK (completed_on BETWEEN DATE '0001-01-01' AND DATE '9999-12-31'),
    PRIMARY KEY (account_id, habit_id, part_id, completed_on),
    FOREIGN KEY (account_id, habit_id, part_id) REFERENCES habit_parts(account_id, habit_id, id)
);

CREATE INDEX IF NOT EXISTS habit_part_completions_by_day ON habit_part_completions (account_id, habit_id, completed_on);
