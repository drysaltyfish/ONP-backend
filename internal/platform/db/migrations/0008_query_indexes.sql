-- Read-path index of the record list (ticket 08).
--
-- The default list order is creation time ascending with the record ID as the
-- stable tiebreak, and cursor pagination walks exactly that order. The index is
-- partial on the active rows: the read path always filters deleted_at IS NULL,
-- and a partial index keeps the ordering usable (a trailing `deleted_at IS NULL`
-- column would not let the planner treat the prefix as an ordered scan).
--
-- No new table is needed: this migration only adds an index.

CREATE INDEX IF NOT EXISTS records_list_idx
    ON records (table_id, created_at, id) WHERE deleted_at IS NULL;