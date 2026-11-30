ALTER TABLE inventory_lots
    ADD COLUMN expires_on date CHECK (expires_on BETWEEN DATE '0001-01-01' AND DATE '9999-12-31');
