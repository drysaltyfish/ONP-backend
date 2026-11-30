-- Table views (ticket 09).
--
-- M1 stores grid views only: the configuration is one JSON document holding the
-- filter, the sort keys, the field list (visibility, order, column width) and
-- the row height. Group, form and sharing configuration are M2 features and are
-- never persisted, so no separate columns exist for them.
--
-- Names are unique per table among active views only, and case-insensitively;
-- a view is soft deleted so its id is never reused for a different object.
-- Every table (including the default table of an application) also gets one
-- default view created inside the table-creation transaction.

CREATE TABLE IF NOT EXISTS views (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    table_id text NOT NULL REFERENCES tables(id) ON DELETE CASCADE,
    name text NOT NULL,
    type text NOT NULL,
    visibility text NOT NULL,
    created_by text,
    config jsonb NOT NULL DEFAULT '{}'::jsonb,
    version integer NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    deleted_at timestamptz
);

CREATE UNIQUE INDEX IF NOT EXISTS views_table_name_key ON views (table_id, lower(name)) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS views_table_idx ON views (table_id, deleted_at);
CREATE INDEX IF NOT EXISTS views_tenant_idx ON views (tenant_id, deleted_at);
