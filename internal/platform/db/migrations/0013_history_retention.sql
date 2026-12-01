-- Operation-log history and the suppressed broadcast state (ticket 04).
--
-- The history endpoints read the operation log by record and by table, ordered
-- by write time. M1 only indexed the sequence walk (resume) and the per-field
-- version walk (cell baseline), so both history orders were a sequential scan of
-- the table's log.
--
-- The record index is not scoped by table: a record id is unique per tenant and
-- the record-level history endpoint resolves the table from the record, so the
-- read is "all entries of this record, newest first".
--
-- A bulk write (import, table-level restore) suppresses its per-operation
-- broadcast and publishes one summary frame instead, which needs a fourth
-- broadcast state. The state is written inside the same insert as the operation,
-- so the constraint has to accept it before those paths land.

ALTER TABLE operations DROP CONSTRAINT IF EXISTS operations_broadcast_status_check;
ALTER TABLE operations ADD CONSTRAINT operations_broadcast_status_check
    CHECK (broadcast_status IN ('pending', 'broadcast', 'failed', 'suppressed'));

CREATE INDEX IF NOT EXISTS operations_table_created_idx
    ON operations (table_id, created_at DESC);

CREATE INDEX IF NOT EXISTS operations_record_created_idx
    ON operations (record_id, created_at DESC);
