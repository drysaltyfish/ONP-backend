-- Character-level CRDT text state (ticket 05, spec D5.1–D5.5).
--
-- A text cell is one Y.Text document, one row of text_crdt, keyed by
-- (table, record, field): the document granularity is the cell, so a record's
-- text fields never share an update history (spec D5.2).
--
-- text_crdt holds the compacted baseline: state is a full Yjs V1 update,
-- state_vector the matching state vector (so a peer can ask "what am I
-- missing"), and through_seq the table sequence number the baseline covers.
-- text_crdt_updates holds the deltas after that baseline, keyed by the
-- sequence number of the operation that produced them: the insert is an
-- ON CONFLICT DO NOTHING, so a replayed collaboration delivery appends the
-- same delta once. Compaction writes a new baseline and deletes the deltas it
-- covers in the same transaction (spec D5.3).
--
-- records.data keeps the rendered text: it is the derived value every reader,
-- the search index and the export use, and it is never the baseline of a
-- merge. Only this table pair is.
CREATE TABLE IF NOT EXISTS text_crdt (
    table_id text NOT NULL REFERENCES tables(id) ON DELETE CASCADE,
    record_id text NOT NULL REFERENCES records(id) ON DELETE CASCADE,
    field_id text NOT NULL,
    state bytea NOT NULL,
    state_vector bytea NOT NULL,
    through_seq bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (table_id, record_id, field_id)
);

CREATE TABLE IF NOT EXISTS text_crdt_updates (
    table_id text NOT NULL REFERENCES tables(id) ON DELETE CASCADE,
    record_id text NOT NULL,
    field_id text NOT NULL,
    seq bigint NOT NULL,
    update bytea NOT NULL,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (table_id, record_id, field_id, seq)
);

-- The delta walk of one document is the primary key prefix, so no extra index
-- is needed for "the deltas after through_seq" or for the compaction count.
