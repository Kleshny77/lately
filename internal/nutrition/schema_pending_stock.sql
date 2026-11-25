CREATE TABLE meal_pending_stock_debits (
    account_id text NOT NULL,
    meal_id uuid NOT NULL,
    reason text NOT NULL CHECK (reason IN ('lot_unknown', 'unit_unknown')),
    PRIMARY KEY (account_id, meal_id),
    FOREIGN KEY (account_id, meal_id) REFERENCES meals (account_id, id)
);
