-- View sharing (ticket 10).
--
-- A restricted view names the subjects (users or groups) that may see it; the
-- whitelist is the only source of that decision, so it lives next to the view
-- instead of inside its JSON configuration. A personal view keeps its
-- created_by rule: subjects are never stored for it, and a binding never
-- widens it.
--
-- A share token unlocks one view (its visibility and its configuration) for a
-- caller who is already authenticated. Only the SHA-256 hash of the secret is
-- stored: the plaintext exists exactly once, in the creation response. Revoking
-- sets revoked_at; expiry is expires_at; both take effect on the next request
-- because every read checks the row.

CREATE TABLE IF NOT EXISTS view_subjects (
    view_id text NOT NULL REFERENCES views(id) ON DELETE CASCADE,
    subject_type text NOT NULL CHECK (subject_type IN ('user', 'group')),
    subject_id text NOT NULL,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (view_id, subject_type, subject_id)
);

CREATE INDEX IF NOT EXISTS view_subjects_subject_idx ON view_subjects (subject_type, subject_id);

-- The M2 binding level: a role binding may now target one view (D2.6). The
-- check is widened, never relaxed for the other levels.
ALTER TABLE role_bindings DROP CONSTRAINT IF EXISTS role_bindings_resource_type_check;
ALTER TABLE role_bindings ADD CONSTRAINT role_bindings_resource_type_check
    CHECK (resource_type IN ('app', 'table', 'view'));

CREATE TABLE IF NOT EXISTS view_share_tokens (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    view_id text NOT NULL REFERENCES views(id) ON DELETE CASCADE,
    token_hash text NOT NULL,
    created_by text,
    expires_at timestamptz,
    revoked_at timestamptz,
    created_at timestamptz NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS view_share_tokens_hash_key ON view_share_tokens (token_hash);
CREATE INDEX IF NOT EXISTS view_share_tokens_view_idx ON view_share_tokens (view_id) WHERE revoked_at IS NULL;
