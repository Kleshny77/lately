ALTER TABLE inventory_lots
    ADD COLUMN bundle_parent_lot_id uuid,
    ADD COLUMN finished_at timestamptz,
    ADD FOREIGN KEY (account_id, bundle_parent_lot_id) REFERENCES inventory_lots (account_id, id),
    ADD CHECK (finished_at IS NULL OR remaining_quantity_milli = 0),
    DROP CONSTRAINT inventory_lots_one_source,
    ADD CONSTRAINT inventory_lots_one_source CHECK (
        (receipt_id IS NOT NULL AND item_position IS NOT NULL
            AND manual_product_id IS NULL AND manual_name IS NULL AND manual_purchased_at IS NULL
            AND manual_operation_id IS NULL AND manual_fingerprint IS NULL AND bundle_parent_lot_id IS NULL)
        OR
        (receipt_id IS NULL AND item_position IS NULL
            AND manual_product_id IS NOT NULL AND manual_name IS NOT NULL AND manual_purchased_at IS NOT NULL
            AND received_quantity_milli <= 9007199254740991
            AND ((bundle_parent_lot_id IS NULL AND manual_operation_id IS NOT NULL AND manual_fingerprint IS NOT NULL)
                OR (bundle_parent_lot_id IS NOT NULL AND manual_operation_id IS NULL AND manual_fingerprint IS NULL)))
    );

CREATE TABLE stock_package_operations (
    account_id text NOT NULL,
    operation_id text NOT NULL,
    lot_id uuid NOT NULL,
    fingerprint bytea NOT NULL CHECK (octet_length(fingerprint) = 32),
    response jsonb NOT NULL,
    removed_quantity_milli bigint NOT NULL CHECK (removed_quantity_milli >= 0),
    applied_at timestamptz NOT NULL,
    PRIMARY KEY (account_id, operation_id),
    FOREIGN KEY (account_id, lot_id) REFERENCES inventory_lots (account_id, id)
);
CREATE INDEX stock_package_operations_by_lot ON stock_package_operations (account_id, lot_id, applied_at);
