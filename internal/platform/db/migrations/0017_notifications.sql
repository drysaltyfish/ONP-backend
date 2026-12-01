-- Mentions and notifications (ticket 13).
--
-- A mention is the structural form of an @ in a comment: the principal the
-- author named, either a user or a group, and whether that mention produced a
-- notification. The comment body keeps the plain text; a mention row never
-- rewrites it. A principal outside the tenant, a missing one and a disabled
-- one leave no row at all, so the table cannot be used to probe for accounts.
--
-- A notification is one row per recipient. It is written only when the mention
-- resolved to a user who may read the record, so the inbox never exposes a
-- record the recipient cannot already open. M2 stops at delivery and reading:
-- subscriptions, webhooks and digests are M4 (F-CLB-006).
--
-- Neither table is part of the collaboration sequence: a mention never changes
-- a record version, never writes an operation and never advances tables.seq.

CREATE TABLE IF NOT EXISTS mentions (
    id text PRIMARY KEY,
    comment_id text NOT NULL REFERENCES comments(id) ON DELETE CASCADE,
    principal_type text NOT NULL CHECK (principal_type IN ('user','group')),
    principal_id text NOT NULL,
    notified boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL
);

-- The two lookups of the table: "what was this comment's @ list" and "where
-- was this principal mentioned".
CREATE INDEX IF NOT EXISTS mentions_comment_idx ON mentions (comment_id);
CREATE INDEX IF NOT EXISTS mentions_principal_idx ON mentions (principal_id, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS mentions_comment_principal_key ON mentions (comment_id, principal_type, principal_id);

CREATE TABLE IF NOT EXISTS notifications (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    user_id text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('mention')),
    actor_id text NOT NULL,
    resource_type text NOT NULL,
    resource_id text NOT NULL,
    payload jsonb NOT NULL DEFAULT '{}'::jsonb,
    read_at timestamptz,
    created_at timestamptz NOT NULL
);

-- The inbox query: one user, unread first-class, newest first.
CREATE INDEX IF NOT EXISTS notifications_user_idx ON notifications (user_id, read_at, created_at DESC);
CREATE INDEX IF NOT EXISTS notifications_tenant_user_idx ON notifications (tenant_id, user_id, created_at DESC);
-- One mention notification per recipient and comment: a duplicated delivery
-- cannot double the unread count.
CREATE UNIQUE INDEX IF NOT EXISTS notifications_mention_key
    ON notifications (user_id, resource_type, resource_id) WHERE kind = 'mention';
