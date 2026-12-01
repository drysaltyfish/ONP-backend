-- Aggregate group indexes (ticket 03).
--
-- An aggregate groups records by the whole stored JSON value of a field, so the
-- useful shape is a btree on the jsonb expression itself, not the text form M1
-- builds for filtering: PostgreSQL can then feed the sorted scan of one table
-- straight into the grouping and avoid a sort of every matched row.
--
-- Fields are user defined, so the index is created per field here. Fields added
-- later are covered by the field index lifecycle (ticket 06), which owns the
-- per-field index set. Text is deliberately absent: a text cell may hold up to
-- 100,000 characters and an entry that large cannot be stored in a btree, so a
-- text group dimension stays a hash aggregate over the filtered rows.
--
-- Multi-value fields (multi select, multi user, duplex link) are grouped by the
-- array as stored and already carry the GIN index the membership filters use;
-- that index is not recreated here.
--
-- No new table: this migration only adds indexes, and it is a no-op on a
-- database without matching fields.

DO $$
DECLARE
    field RECORD;
BEGIN
    FOR field IN
        SELECT id, table_id
        FROM fields
        WHERE deleted_at IS NULL
          AND type IN ('single_select', 'date', 'checkbox', 'user', 'link', 'duplex_link')
    LOOP
        EXECUTE format(
            'CREATE INDEX IF NOT EXISTS %I ON records (table_id, (data->%L)) WHERE deleted_at IS NULL',
            'gidx_' || lower(field.table_id) || '_' || lower(field.id),
            field.id);
    END LOOP;
END
$$;