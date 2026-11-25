ALTER TABLE food_product_composition_versions
    ADD UNIQUE (account_id, id);

ALTER TABLE meals
    ADD COLUMN composition_version_id uuid,
    ADD FOREIGN KEY (account_id, composition_version_id)
        REFERENCES food_product_composition_versions (account_id, id);
