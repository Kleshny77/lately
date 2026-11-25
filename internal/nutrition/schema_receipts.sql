CREATE TABLE food_receipts (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id text NOT NULL REFERENCES accounts(id),
    fn text NOT NULL CHECK (fn ~ '^[0-9]{1,20}$'),
    fd text NOT NULL CHECK (fd ~ '^[0-9]{1,20}$'),
    fp text NOT NULL CHECK (fp ~ '^[0-9]{1,20}$'),
    purchased_at timestamptz NOT NULL,
    store_name text NOT NULL CHECK (char_length(store_name) <= 160),
    UNIQUE (account_id, fn, fd, fp),
    UNIQUE (account_id, id)
);

CREATE TABLE food_receipt_items (
    account_id text NOT NULL,
    receipt_id uuid NOT NULL,
    position integer NOT NULL CHECK (position BETWEEN 1 AND 100),
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 160),
    quantity_milli bigint NOT NULL CHECK (quantity_milli > 0),
    quantity_unit text NOT NULL CHECK (quantity_unit IN ('piece', 'g', 'ml')),
    line_total_kopecks bigint CHECK (line_total_kopecks >= 0),
    PRIMARY KEY (account_id, receipt_id, position),
    FOREIGN KEY (account_id, receipt_id) REFERENCES food_receipts (account_id, id)
);
