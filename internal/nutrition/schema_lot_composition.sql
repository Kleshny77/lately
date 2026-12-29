ALTER TABLE food_product_composition_versions
    ADD COLUMN source_lot_id uuid,
    ADD FOREIGN KEY (account_id, source_lot_id) REFERENCES inventory_lots(account_id, id);
ALTER TABLE product_package_readings
    ADD COLUMN source_lot_id uuid,
    ADD FOREIGN KEY (account_id, source_lot_id) REFERENCES inventory_lots(account_id, id);
CREATE INDEX package_readings_lot_idx ON product_package_readings
    (account_id, source_lot_id, recorded_at DESC, id DESC) WHERE source_lot_id IS NOT NULL;
ALTER TABLE meals
    ADD COLUMN source_lot_id uuid,
    ADD FOREIGN KEY (account_id, source_lot_id) REFERENCES inventory_lots(account_id, id);
