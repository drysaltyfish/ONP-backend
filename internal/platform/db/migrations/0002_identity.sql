CREATE TABLE IF NOT EXISTS tenants (
	id text PRIMARY KEY,
	name text NOT NULL,
	status text NOT NULL DEFAULT 'active' CHECK (status IN ('active','suspended')),
	created_at timestamptz NOT NULL,
	updated_at timestamptz NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS tenants_name_key ON tenants (lower(name));

CREATE TABLE IF NOT EXISTS users (
	id text PRIMARY KEY,
	tenant_id text REFERENCES tenants(id),
	username text NOT NULL,
	email text NOT NULL,
	status text NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
	password_hash text NOT NULL,
	scopes text[] NOT NULL DEFAULT '{}',
	auth_epoch bigint NOT NULL DEFAULT 0,
	external_id text,
	idp text,
	created_at timestamptz NOT NULL,
	updated_at timestamptz NOT NULL
);

-- Usernames and emails are unique within a tenant; platform admins (no
-- tenant) share the same empty namespace so bootstrap stays unambiguous.
CREATE UNIQUE INDEX IF NOT EXISTS users_username_key ON users (COALESCE(tenant_id, ''), lower(username));
CREATE UNIQUE INDEX IF NOT EXISTS users_email_key ON users (COALESCE(tenant_id, ''), lower(email));
CREATE INDEX IF NOT EXISTS users_tenant_idx ON users (tenant_id);

CREATE TABLE IF NOT EXISTS groups (
	id text PRIMARY KEY,
	tenant_id text NOT NULL REFERENCES tenants(id),
	name text NOT NULL,
	created_at timestamptz NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS groups_tenant_name_key ON groups (tenant_id, lower(name));

CREATE TABLE IF NOT EXISTS group_members (
	group_id text NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
	user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	tenant_id text NOT NULL,
	joined_at timestamptz NOT NULL,
	PRIMARY KEY (group_id, user_id)
);

CREATE INDEX IF NOT EXISTS group_members_user_idx ON group_members (user_id);

CREATE TABLE IF NOT EXISTS login_attempts (
	id text PRIMARY KEY,
	tenant_id text,
	user_id text,
	username text NOT NULL,
	ip_hash text NOT NULL DEFAULT '',
	ua_hash text NOT NULL DEFAULT '',
	succeeded boolean NOT NULL,
	created_at timestamptz NOT NULL
);

CREATE INDEX IF NOT EXISTS login_attempts_user_time_idx ON login_attempts (user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS login_attempts_username_time_idx ON login_attempts (lower(username), created_at DESC);

CREATE TABLE IF NOT EXISTS refresh_tokens (
	id text PRIMARY KEY,
	tenant_id text,
	user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	family_id text NOT NULL,
	token_hash text NOT NULL UNIQUE,
	issued_at timestamptz NOT NULL,
	expires_at timestamptz NOT NULL,
	used_at timestamptz,
	revoked_at timestamptz,
	replaced_by text
);

CREATE INDEX IF NOT EXISTS refresh_tokens_family_idx ON refresh_tokens (family_id);
CREATE INDEX IF NOT EXISTS refresh_tokens_user_idx ON refresh_tokens (user_id);
