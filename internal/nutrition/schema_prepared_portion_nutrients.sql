CREATE TABLE prepared_portion_nutrients (
    account_id text NOT NULL,
    meal_id uuid NOT NULL,
    revision bigint NOT NULL,
    nutrient_code text NOT NULL CHECK (nutrient_code COLLATE "C" ~ '^[a-z][a-z0-9_]{0,63}$'),
    unit text NOT NULL CHECK (
        (nutrient_code = 'energy' AND unit = 'kcal') OR (nutrient_code <> 'energy' AND unit = 'g')
    ),
    amount numeric(52, 12) NOT NULL CHECK (amount >= 0 AND amount <> 'NaN'::numeric),
    PRIMARY KEY (account_id, meal_id, revision, nutrient_code),
    FOREIGN KEY (account_id, meal_id, revision) REFERENCES meal_revisions (account_id, meal_id, revision)
        DEFERRABLE INITIALLY DEFERRED
);
