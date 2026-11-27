ALTER TABLE meals
    ADD COLUMN voice_transcript text,
    ADD CONSTRAINT meal_voice_transcript_length_check
        CHECK (char_length(voice_transcript) BETWEEN 1 AND 2000);
