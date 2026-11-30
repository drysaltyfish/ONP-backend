-- Configuration storage: one row per (scope, tenant, key) and an immutable
-- version history holding the complete snapshot of each successful write.
-- Global keys use an empty tenant_id so the primary key stays non-nullable.

CREATE TABLE IF NOT EXISTS configs (
	scope text NOT NULL CHECK (scope IN ('global','tenant')),
	tenant_id text NOT NULL DEFAULT '',
	key text NOT NULL,
	value jsonb NOT NULL,
	updated_by text NOT NULL DEFAULT '',
	updated_at timestamptz NOT NULL,
	PRIMARY KEY (scope, tenant_id, key)
);

CREATE INDEX IF NOT EXISTS configs_tenant_idx ON configs (tenant_id) WHERE tenant_id <> '';

CREATE TABLE IF NOT EXISTS config_versions (
	version bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	scope text NOT NULL CHECK (scope IN ('global','tenant')),
	tenant_id text NOT NULL DEFAULT '',
	snapshot jsonb NOT NULL,
	changes jsonb NOT NULL DEFAULT '[]'::jsonb,
	actor_id text NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL
);

CREATE INDEX IF NOT EXISTS config_versions_scope_idx
	ON config_versions (scope, tenant_id, version DESC);
