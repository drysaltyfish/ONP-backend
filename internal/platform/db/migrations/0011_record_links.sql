-- record_links is the single source of truth of every relation value.
--
-- One row is one directed edge: the relation field field_id of
-- (table_id, record_id) points at target_record_id of target_table_id. A
-- bidirectional relation keeps one row per side, so the derived snapshot of
-- each side (records.data) can be rebuilt from that side's own edges.
--
-- records.data keeps the derived value: a single target id for the M1 link
-- type, an ordered id array for the M2 duplex_link type. Only the write path
-- of ticket 02 writes both: it writes the edges first and then derives the
-- snapshot, so the two can never disagree by construction.
CREATE TABLE IF NOT EXISTS record_links (
    id text PRIMARY KEY,
    tenant_id text NOT NULL,
    app_id text NOT NULL,
    table_id text NOT NULL REFERENCES tables(id) ON DELETE CASCADE,
    record_id text NOT NULL,
    field_id text NOT NULL,
    target_table_id text NOT NULL,
    target_record_id text NOT NULL,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    deleted_at timestamptz
);

-- One live edge per (record, field, target). The prefix (table_id, record_id)
-- also serves "every edge of one record", which is why no separate index is
-- declared for that direction.
CREATE UNIQUE INDEX IF NOT EXISTS record_links_field_key
    ON record_links (table_id, record_id, field_id, target_record_id) WHERE deleted_at IS NULL;

-- The reverse read: "who references this record" of a target table.
CREATE INDEX IF NOT EXISTS record_links_target_idx
    ON record_links (target_table_id, target_record_id) WHERE deleted_at IS NULL;

-- The maintenance scans: every live edge of one field, and the orphan check.
CREATE INDEX IF NOT EXISTS record_links_field_idx
    ON record_links (field_id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS record_links_target_table_idx
    ON record_links (target_table_id) WHERE deleted_at IS NULL;

-- link_backfill_record_links turns stored relation snapshots into edges.
--
-- It is idempotent: the primary key and the unique index both absorb a repeated
-- run (ON CONFLICT DO NOTHING), so the migration, an operator and the test
-- suite can all call it without counting edges twice. A row without edges is
-- invisible to the backfill because its stored cell is the source.
--
-- The two arguments narrow the run to one table and one field; the restore path
-- of a deleted relation field calls it that way to rebuild that field's edges.
CREATE OR REPLACE FUNCTION link_backfill_record_links(only_table text DEFAULT NULL, only_field text DEFAULT NULL) RETURNS bigint
LANGUAGE plpgsql AS $$
DECLARE
    inserted bigint := 0;
    step bigint;
BEGIN
    -- Single-value link cells of M1.
    INSERT INTO record_links (id, tenant_id, app_id, table_id, record_id, field_id,
                              target_table_id, target_record_id, created_at, updated_at)
    SELECT 'blf_' || md5(r.table_id || ':' || r.id || ':' || f.id || ':' || (r.data ->> f.id)),
           r.tenant_id, t.app_id, r.table_id, r.id, f.id,
           f.property ->> 'target_table_id', r.data ->> f.id, now(), now()
    FROM records r
    JOIN tables t ON t.id = r.table_id
    JOIN fields f ON f.table_id = r.table_id AND f.type = 'link' AND f.deleted_at IS NULL
    WHERE f.property ->> 'target_table_id' IS NOT NULL
      AND jsonb_typeof(r.data -> f.id) = 'string'
      AND r.data ->> f.id <> ''
      AND (only_table IS NULL OR r.table_id = only_table)
      AND (only_field IS NULL OR f.id = only_field)
    ON CONFLICT DO NOTHING;
    GET DIAGNOSTICS step = ROW_COUNT;
    inserted := inserted + step;

    -- Multi-value duplex cells of M2.
    INSERT INTO record_links (id, tenant_id, app_id, table_id, record_id, field_id,
                              target_table_id, target_record_id, created_at, updated_at)
    SELECT 'blf_' || md5(r.table_id || ':' || r.id || ':' || f.id || ':' || cell.value),
           r.tenant_id, t.app_id, r.table_id, r.id, f.id,
           f.property ->> 'target_table_id', cell.value, now(), now()
    FROM records r
    JOIN tables t ON t.id = r.table_id
    JOIN fields f ON f.table_id = r.table_id AND f.type = 'duplex_link' AND f.deleted_at IS NULL
    CROSS JOIN LATERAL jsonb_array_elements_text(
        CASE WHEN jsonb_typeof(r.data -> f.id) = 'array' THEN r.data -> f.id ELSE '[]'::jsonb END
    ) AS cell(value)
    WHERE f.property ->> 'target_table_id' IS NOT NULL
      AND cell.value <> ''
      AND (only_table IS NULL OR r.table_id = only_table)
      AND (only_field IS NULL OR f.id = only_field)
    ON CONFLICT DO NOTHING;
    GET DIAGNOSTICS step = ROW_COUNT;
    inserted := inserted + step;

    RETURN inserted;
END $$;

SELECT link_backfill_record_links();

-- The backfill must account for every stored relation cell. A mismatch aborts
-- the migration with a sample, so a partially backfilled database can never be
-- mistaken for a consistent one.
DO $$
DECLARE
    missing bigint;
    sample text;
BEGIN
    WITH diff AS (
        SELECT r.table_id || '/' || r.id || '/' || f.id AS cell
        FROM records r
        JOIN fields f ON f.table_id = r.table_id AND f.deleted_at IS NULL
        WHERE f.type = 'link'
          AND f.property ->> 'target_table_id' IS NOT NULL
          AND jsonb_typeof(r.data -> f.id) = 'string'
          AND r.data ->> f.id <> ''
          AND NOT EXISTS (
              SELECT 1 FROM record_links l
              WHERE l.table_id = r.table_id AND l.record_id = r.id AND l.field_id = f.id
                AND l.target_record_id = r.data ->> f.id AND l.deleted_at IS NULL)
        UNION ALL
        SELECT r.table_id || '/' || r.id || '/' || f.id || '#' || cell.value
        FROM records r
        JOIN fields f ON f.table_id = r.table_id AND f.deleted_at IS NULL
        CROSS JOIN LATERAL jsonb_array_elements_text(
            CASE WHEN jsonb_typeof(r.data -> f.id) = 'array' THEN r.data -> f.id ELSE '[]'::jsonb END
        ) AS cell(value)
        WHERE f.type = 'duplex_link'
          AND f.property ->> 'target_table_id' IS NOT NULL
          AND cell.value <> ''
          AND NOT EXISTS (
              SELECT 1 FROM record_links l
              WHERE l.table_id = r.table_id AND l.record_id = r.id AND l.field_id = f.id
                AND l.target_record_id = cell.value AND l.deleted_at IS NULL)
    )
    SELECT count(*), (SELECT string_agg(cell, ', ') FROM (SELECT cell FROM diff ORDER BY cell LIMIT 5) limited)
    INTO missing, sample
    FROM diff;
    IF missing > 0 THEN
        RAISE EXCEPTION 'record_links backfill left % relation cell(s) without an edge; sample: %',
            missing, COALESCE(sample, 'none');
    END IF;
END $$;
