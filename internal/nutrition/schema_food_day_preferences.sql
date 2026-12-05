CREATE TABLE food_day_preferences (
    account_id text PRIMARY KEY REFERENCES accounts(id),
    time_zone text NOT NULL CHECK (char_length(time_zone) BETWEEN 1 AND 128),
    bedtime text CHECK (bedtime IS NULL OR bedtime ~ '^([01][0-9]|2[0-3]):[0-5][0-9]$')
);
