-- Record and cell comments (ticket 07).
--
-- A comment belongs to one record of one table. field_id is set for a cell
-- comment and empty for a record comment. Replies stay one level deep: a
-- top-level comment has no parent and no root, a reply carries the thread root
-- in root_id and the comment it answered in parent_id. Resolving is a flag
-- pair, and deleting is soft so the audit trail keeps pointing at a row.
--
-- Comments are outside the collaboration sequence: they never change the record
-- version, never write operations and never advance tables.seq. The per-record
-- cap of 1,000 active comments is enforced inside the record row lock, so the
-- count and the insert cannot interleave with another comment write.

CREATE TABLE IF NOT EXISTS comments (
    id text PRIMARY KEY,
    tenant_id text NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    app_id text NOT NULL,
    table_id text NOT NULL REFERENCES tables(id) ON DELETE CASCADE,
    record_id text NOT NULL,
    field_id text,
    parent_id text,
    root_id text,
    author_id text NOT NULL,
    body text NOT NULL,
    mentions jsonb NOT NULL DEFAULT '[]'::jsonb,
    resolved_at timestamptz,
    resolved_by text,
    deleted_at timestamptz,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL
);

CREATE INDEX IF NOT EXISTS comments_record_idx ON comments (record_id, created_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS comments_table_idx ON comments (table_id, created_at DESC);
CREATE INDEX IF NOT EXISTS comments_root_idx ON comments (root_id);
