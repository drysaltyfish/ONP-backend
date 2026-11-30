-- Operations log of the record write path (ticket 07).
--
-- The records, tables and record_unique_values tables were created by 0006;
-- this migration only adds the per-cell operations log. Every committed write
-- appends one row per changed cell (or one row per record-level event) with
-- the table sequence number, so ticket 10 can replay "since" and the admin can
-- find operations whose broadcast failed.
--
-- Primary key is (table_id, seq): the sequence is allocated once per write
-- transaction in tables.seq and is monotonic per table. A client operation id
-- is unique per table and actor, which is how a duplicated collaboration
-- delivery is recognised without allocating a new sequence number.

CREATE TABLE IF NOT EXISTS operations (
    tenant_id text NOT NULL,
    table_id text NOT NULL REFERENCES tables(id) ON DELETE CASCADE,
    seq bigint NOT NULL,
    record_id text NOT NULL,
    field_id text,
    actor_id text NOT NULL,
    base_version bigint NOT NULL DEFAULT 0,
    result_version bigint NOT NULL,
    kind text NOT NULL CHECK (kind IN ('cell_write','record_deleted','record_restored')),
    before_value jsonb,
    after_value jsonb,
    request_id text NOT NULL DEFAULT '',
    client_op_id text,
    broadcast_status text NOT NULL DEFAULT 'pending' CHECK (broadcast_status IN ('pending','broadcast','failed')),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (table_id, seq)
);

CREATE UNIQUE INDEX IF NOT EXISTS operations_client_op_key
    ON operations (table_id, actor_id, client_op_id) WHERE client_op_id IS NOT NULL;

-- Field-value history lookups (FieldValueAtVersion) walk backwards by version.
CREATE INDEX IF NOT EXISTS operations_record_field_idx
    ON operations (table_id, record_id, field_id, result_version DESC, seq DESC);

-- Resume/snapshot reads walk forward by sequence number.
CREATE INDEX IF NOT EXISTS operations_table_seq_idx ON operations (table_id, seq);

-- Unbroadcast operations are the administrative backlog of ticket 10.
CREATE INDEX IF NOT EXISTS operations_pending_idx
    ON operations (table_id, broadcast_status) WHERE broadcast_status <> 'broadcast';
