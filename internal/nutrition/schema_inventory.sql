CREATE TABLE inventory_lots (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id text NOT NULL,
    receipt_id uuid NOT NULL,
    item_position integer NOT NULL,
    received_quantity_milli bigint NOT NULL CHECK (received_quantity_milli > 0),
    remaining_quantity_milli bigint NOT NULL CHECK (
        remaining_quantity_milli >= 0 AND remaining_quantity_milli <= received_quantity_milli
    ),
    quantity_unit text NOT NULL CHECK (quantity_unit IN ('piece', 'g', 'ml')),
    received_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    UNIQUE (account_id, id),
    UNIQUE (account_id, receipt_id, item_position),
    FOREIGN KEY (account_id, receipt_id, item_position)
        REFERENCES food_receipt_items (account_id, receipt_id, position)
);

CREATE TABLE meal_stock_debits (
    account_id text NOT NULL,
    meal_id uuid NOT NULL,
    lot_id uuid NOT NULL,
    quantity_milli bigint NOT NULL CHECK (quantity_milli > 0),
    debited_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    restored_at timestamptz,
    PRIMARY KEY (account_id, meal_id),
    FOREIGN KEY (account_id, meal_id) REFERENCES meals (account_id, id),
    FOREIGN KEY (account_id, lot_id) REFERENCES inventory_lots (account_id, id)
);
CREATE INDEX meal_stock_debits_by_lot ON meal_stock_debits (account_id, lot_id);
