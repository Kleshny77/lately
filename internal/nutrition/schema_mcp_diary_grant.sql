ALTER TABLE mcp_grants
    ADD COLUMN diary_access text NOT NULL DEFAULT 'off'
    CHECK (diary_access IN ('off', 'events', 'transcript'));
