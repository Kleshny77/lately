ALTER TABLE inventory_counts
    ADD UNIQUE (account_id, id);

ALTER TABLE meal_stock_debits
    ADD COLUMN spent_not_before timestamptz,
    ADD COLUMN spent_not_after timestamptz,
    ADD COLUMN time_count_id uuid,
    ADD COLUMN count_position text,
    ADD FOREIGN KEY (account_id, time_count_id) REFERENCES inventory_counts (account_id, id),
    ADD CHECK (
        (spent_not_before IS NULL AND spent_not_after IS NULL
            AND time_count_id IS NULL AND count_position IS NULL)
        OR
        (spent_not_before IS NOT NULL AND spent_not_after IS NOT NULL
            AND spent_not_before <= spent_not_after
            AND ((time_count_id IS NULL AND count_position IS NULL)
                OR (time_count_id IS NOT NULL AND count_position IS NOT NULL AND count_position IN ('before', 'after'))))
    );

ALTER TABLE meal_pending_stock_debits
    DROP CONSTRAINT meal_pending_stock_debits_reason_check,
    ADD COLUMN proposed_lot_id uuid,
    ADD COLUMN proposed_quantity_milli bigint CHECK (proposed_quantity_milli > 0),
    ADD COLUMN time_count_id uuid,
    ADD FOREIGN KEY (account_id, proposed_lot_id) REFERENCES inventory_lots (account_id, id),
    ADD FOREIGN KEY (account_id, time_count_id) REFERENCES inventory_counts (account_id, id),
    ADD CHECK (
        (reason IN ('lot_unknown', 'unit_unknown') AND proposed_lot_id IS NULL
            AND proposed_quantity_milli IS NULL AND time_count_id IS NULL)
        OR
        (reason = 'timing_unknown' AND proposed_lot_id IS NOT NULL
            AND proposed_quantity_milli IS NOT NULL AND time_count_id IS NOT NULL)
    );
