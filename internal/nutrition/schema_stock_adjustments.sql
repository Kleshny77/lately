CREATE TABLE inventory_lot_adjustments (
    account_id text NOT NULL,
    operation_id text NOT NULL,
    lot_id uuid NOT NULL,
    quantity_milli bigint NOT NULL CHECK (quantity_milli > 0),
    quantity_unit text NOT NULL CHECK (quantity_unit IN ('piece', 'g', 'ml')),
    adjusted_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    remaining_quantity_milli bigint NOT NULL CHECK (remaining_quantity_milli >= 0),
    PRIMARY KEY (account_id, operation_id),
    FOREIGN KEY (account_id, lot_id) REFERENCES inventory_lots (account_id, id)
);
CREATE INDEX inventory_lot_adjustments_by_lot ON inventory_lot_adjustments (account_id, lot_id, adjusted_at);
