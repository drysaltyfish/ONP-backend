-- Roles and role bindings for the authorization slice.
--
-- M1 does not create an apps table (ticket 06 owns it), so app_id is a plain
-- text column without a foreign key. Tables are owned by ticket 06 as well;
-- role_bindings therefore references table IDs by text only.

CREATE TABLE IF NOT EXISTS roles (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    app_id text NOT NULL,
    name text NOT NULL,
    system boolean NOT NULL DEFAULT false,
    permissions jsonb NOT NULL DEFAULT '{}'::jsonb,
    row_predicate jsonb,
    field_perms jsonb,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS roles_app_name_key ON roles (tenant_id, app_id, lower(name));
CREATE INDEX IF NOT EXISTS roles_app_idx ON roles (tenant_id, app_id);

CREATE TABLE IF NOT EXISTS role_bindings (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    app_id text NOT NULL,
    role_id text NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
    principal_type text NOT NULL CHECK (principal_type IN ('user','group')),
    principal_id text NOT NULL,
    resource_type text NOT NULL CHECK (resource_type IN ('app','table')),
    resource_id text NOT NULL,
    created_at timestamptz NOT NULL
);

-- Idempotent binding: the same principal may hold a role on a resource once.
CREATE UNIQUE INDEX IF NOT EXISTS role_bindings_key
    ON role_bindings (role_id, principal_type, principal_id, resource_type, resource_id);
CREATE INDEX IF NOT EXISTS role_bindings_principal_idx
    ON role_bindings (tenant_id, principal_type, principal_id);
CREATE INDEX IF NOT EXISTS role_bindings_scope_idx
    ON role_bindings (tenant_id, app_id, resource_type, resource_id);
CREATE INDEX IF NOT EXISTS role_bindings_role_idx ON role_bindings (role_id);
