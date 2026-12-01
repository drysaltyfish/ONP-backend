-- Derived full-table search index (M2 ticket 17, spec D7.2/D7.3).
--
-- record_search holds one row per (table, record, field) of a text-like cell:
-- tokens is the gse token space of that cell, joined by single spaces and never
-- carrying punctuation, so the same string is the tsvector source on both sides
-- of a match. The row is derived from records.data one way (spec D5.5): the
-- record write path upserts it inside the write transaction, so a committed
-- record is searchable and a rolled back one leaves no trace.
--
-- The GIN expression index is the only access path of the match: the search
-- statement repeats the exact expression to_tsvector('simple', tokens), which
-- is IMMUTABLE because the configuration is a literal. No PostgreSQL extension
-- is required.
CREATE TABLE IF NOT EXISTS record_search (
    table_id text NOT NULL REFERENCES tables(id) ON DELETE CASCADE,
    record_id text NOT NULL REFERENCES records(id) ON DELETE CASCADE,
    field_id text NOT NULL,
    tokens text NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (table_id, record_id, field_id)
);

-- The field of a record is the search granularity: a hit never comes from a
-- field the caller may not read, because the query restricts field_id to the
-- readable text fields before it looks at tokens.
CREATE INDEX IF NOT EXISTS record_search_tokens_gin ON record_search
  USING gin (to_tsvector('simple', tokens));

-- The index is also keyed by record, so dropping one record (or one table)
-- does not scan the whole index.
CREATE INDEX IF NOT EXISTS record_search_record_idx ON record_search (table_id, record_id);

-- Every tenant that already has records at the time this migration runs may
-- hold cells this build has never tokenized (an upgrade from M1, or a dictionary
-- change). The search service treats a stored model that differs from the
-- running model as "rebuild required": the first search of that tenant enqueues
-- the rebuild job and answers 409 search.reindex_required until it finished
-- (spec D7.3). A tenant without records gets no row: everything it writes from
-- now on is indexed synchronously, so it starts ready.
INSERT INTO configs (scope, tenant_id, key, value, updated_by, updated_at)
SELECT 'tenant', t.id, 'search.model', '"pending"'::jsonb, '', now()
FROM tenants t
WHERE EXISTS (SELECT 1 FROM records r WHERE r.tenant_id = t.id)
ON CONFLICT (scope, tenant_id, key) DO NOTHING;