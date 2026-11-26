ALTER TABLE inventory_lots
    ALTER COLUMN receipt_id DROP NOT NULL,
    ALTER COLUMN item_position DROP NOT NULL,
    ADD COLUMN manual_product_id uuid,
    ADD COLUMN manual_name text CHECK (char_length(manual_name) BETWEEN 1 AND 160),
    ADD COLUMN manual_purchased_at timestamptz,
    ADD COLUMN manual_operation_id text,
    ADD COLUMN manual_fingerprint bytea CHECK (octet_length(manual_fingerprint) = 32),
    ADD UNIQUE (account_id, manual_operation_id),
    ADD FOREIGN KEY (account_id, manual_product_id) REFERENCES food_products (account_id, id),
    ADD CONSTRAINT inventory_lots_one_source CHECK (
        (receipt_id IS NOT NULL AND item_position IS NOT NULL
            AND manual_product_id IS NULL AND manual_name IS NULL AND manual_purchased_at IS NULL
            AND manual_operation_id IS NULL AND manual_fingerprint IS NULL)
        OR
        (receipt_id IS NULL AND item_position IS NULL
            AND manual_product_id IS NOT NULL AND manual_name IS NOT NULL AND manual_purchased_at IS NOT NULL
            AND manual_operation_id IS NOT NULL AND manual_fingerprint IS NOT NULL
            AND received_quantity_milli <= 9007199254740991)
    );

ALTER TABLE mcp_grants
    ADD COLUMN can_inventory_write boolean NOT NULL DEFAULT false,
    DROP CONSTRAINT mcp_grants_check,
    ADD CONSTRAINT mcp_grants_has_capability CHECK (can_read OR can_write OR can_inventory_write);
