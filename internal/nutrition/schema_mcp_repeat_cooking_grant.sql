ALTER TABLE mcp_grants
    ADD COLUMN can_repeat_cooking boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT mcp_grants_repeat_cooking_requires_inventory
        CHECK (NOT can_repeat_cooking OR can_inventory_write);
