-- Applications, data tables, fields and the cell values ticket 06 manages.
--
-- records is created here because ticket 06 physically reads and writes
-- records.data: it archives a deleted field's values, converts them on a
-- whitelisted type change, backfills the unique-value helper table and builds
-- the per-field expression index on records.data. Ticket 07 extends this table
-- with the operations log and the write path over the same shape.

CREATE TABLE IF NOT EXISTS apps (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name text NOT NULL,
    description text,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    deleted_at timestamptz
);

-- Names are unique per tenant among active apps only, and case-insensitively.
CREATE UNIQUE INDEX IF NOT EXISTS apps_tenant_name_key ON apps (tenant_id, lower(name)) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS apps_tenant_idx ON apps (tenant_id, deleted_at);

CREATE TABLE IF NOT EXISTS tables (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    app_id text NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
    name text NOT NULL,
    seq bigint NOT NULL DEFAULT 0,
    auto_number_seq bigint NOT NULL DEFAULT 0,
    record_count bigint NOT NULL DEFAULT 0,
    field_count integer NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    deleted_at timestamptz
);

CREATE UNIQUE INDEX IF NOT EXISTS tables_app_name_key ON tables (app_id, lower(name)) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS tables_app_idx ON tables (app_id, deleted_at);
CREATE INDEX IF NOT EXISTS tables_tenant_idx ON tables (tenant_id, deleted_at);

CREATE TABLE IF NOT EXISTS fields (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    table_id text NOT NULL REFERENCES tables(id) ON DELETE CASCADE,
    name text NOT NULL,
    type text NOT NULL,
    description text,
    "position" integer NOT NULL,
    is_primary boolean NOT NULL DEFAULT false,
    required boolean NOT NULL DEFAULT false,
    unique_flag boolean NOT NULL DEFAULT false,
    options jsonb NOT NULL DEFAULT '[]'::jsonb,
    property jsonb NOT NULL DEFAULT '{}'::jsonb,
    system boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    deleted_at timestamptz
);

CREATE UNIQUE INDEX IF NOT EXISTS fields_table_name_key ON fields (table_id, lower(name)) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS fields_primary_key ON fields (table_id) WHERE is_primary AND deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS fields_table_position_idx ON fields (table_id, "position");

CREATE TABLE IF NOT EXISTS records (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    table_id text NOT NULL REFERENCES tables(id) ON DELETE CASCADE,
    data jsonb NOT NULL DEFAULT '{}'::jsonb,
    version bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL,
    created_by text,
    updated_at timestamptz NOT NULL,
    updated_by text,
    deleted_at timestamptz
);

CREATE INDEX IF NOT EXISTS records_table_idx ON records (table_id, deleted_at, id);

-- The unique helper table replaces a per-field unique index on a dynamic
-- column. The primary key uses a hash of the normalized value so long text
-- stays inside the btree index size limit; empty values never enter the table.
CREATE TABLE IF NOT EXISTS record_unique_values (
    tenant_id text NOT NULL,
    table_id text NOT NULL REFERENCES tables(id) ON DELETE CASCADE,
    field_id text NOT NULL,
    record_id text NOT NULL,
    value text NOT NULL,
    value_hash text NOT NULL,
    PRIMARY KEY (table_id, field_id, value_hash)
);

CREATE INDEX IF NOT EXISTS record_unique_values_record_idx ON record_unique_values (table_id, field_id, record_id);

-- A deleted field keeps its definition and every stored value for the restore
-- window; only the retention job removes the archive physically.
CREATE TABLE IF NOT EXISTS deleted_fields (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    table_id text NOT NULL REFERENCES tables(id) ON DELETE CASCADE,
    field_id text NOT NULL,
    name text NOT NULL,
    type text NOT NULL,
    description text,
    "position" integer NOT NULL,
    is_primary boolean NOT NULL DEFAULT false,
    required boolean NOT NULL DEFAULT false,
    unique_flag boolean NOT NULL DEFAULT false,
    options jsonb NOT NULL DEFAULT '[]'::jsonb,
    property jsonb NOT NULL DEFAULT '{}'::jsonb,
    system boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    deleted_at timestamptz NOT NULL,
    purge_after timestamptz NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS deleted_fields_field_key ON deleted_fields (table_id, field_id);
CREATE INDEX IF NOT EXISTS deleted_fields_table_idx ON deleted_fields (table_id, deleted_at);

CREATE TABLE IF NOT EXISTS deleted_field_values (
    deleted_field_id text NOT NULL REFERENCES deleted_fields(id) ON DELETE CASCADE,
    tenant_id text NOT NULL,
    table_id text NOT NULL,
    record_id text NOT NULL,
    value jsonb NOT NULL,
    PRIMARY KEY (deleted_field_id, record_id)
);

CREATE INDEX IF NOT EXISTS deleted_field_values_record_idx ON deleted_field_values (table_id, record_id);

