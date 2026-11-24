ALTER TABLE accounts
    ADD COLUMN sync_cursor bigint NOT NULL DEFAULT 0 CHECK (sync_cursor >= 0);

ALTER TABLE meals
    ADD COLUMN deleted_at timestamptz;

CREATE TABLE meal_changes (
    account_id text NOT NULL,
    cursor bigint NOT NULL CHECK (cursor > 0),
    meal_id uuid NOT NULL,
    kind text NOT NULL,
    meal jsonb,
    PRIMARY KEY (account_id, cursor),
    FOREIGN KEY (account_id, meal_id) REFERENCES meals (account_id, id),
    CHECK ((kind = 'upsert' AND meal IS NOT NULL) OR (kind = 'delete' AND meal IS NULL))
);
