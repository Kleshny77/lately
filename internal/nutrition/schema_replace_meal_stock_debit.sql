-- Restored debits preserve their count links for the lots they used to cover.
ALTER TABLE meal_stock_debits
    DROP CONSTRAINT meal_stock_debits_pkey,
    ADD COLUMN id uuid NOT NULL DEFAULT gen_random_uuid(),
    ADD PRIMARY KEY (account_id, meal_id, id);

CREATE UNIQUE INDEX meal_stock_debits_one_active
    ON meal_stock_debits (account_id, meal_id) WHERE restored_at IS NULL;
