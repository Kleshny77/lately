ALTER TABLE meal_revisions
    ADD COLUMN voice_transcript text,
    ADD CONSTRAINT meal_revision_voice_transcript_length_check
        CHECK (char_length(voice_transcript) BETWEEN 1 AND 2000);
