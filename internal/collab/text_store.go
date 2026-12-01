package collab

import (
	"context"
	"errors"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

// textKey identifies one collaborative text document: one (record, field) cell
// (spec D5.2).
type textKey struct {
	TableID  string
	RecordID string
	FieldID  string
}

func (k textKey) String() string { return k.TableID + "|" + k.RecordID + "|" + k.FieldID }

// textDelta is one row of text_crdt_updates: the update one committed
// operation integrated, keyed by that operation's sequence number.
type textDelta struct {
	Seq    int64
	Update []byte
}

// textState is the persisted baseline of one document plus the deltas that
// follow it. Found is false when the cell has no baseline yet: the document then
// has to be seeded from the value of records.data.
type textState struct {
	Found       bool
	State       []byte
	StateVector []byte
	ThroughSeq  int64
	Updates     []textDelta
}

// loadText reads the baseline and the deltas after it. It is two statements, not
// one snapshot: every writer of a document serializes on the in-process lock of
// that document (single-instance broadcast, ADR-0002), so no compaction can move
// the baseline between them.
func (st *store) loadText(ctx context.Context, key textKey) (textState, error) {
	var out textState
	if st.pool == nil {
		return out, nil
	}
	var state, stateVector []byte
	var throughSeq int64
	err := st.pool.QueryRow(ctx,
		"SELECT state, state_vector, through_seq FROM text_crdt "+
			"WHERE table_id=$1 AND record_id=$2 AND field_id=$3",
		key.TableID, key.RecordID, key.FieldID).Scan(&state, &stateVector, &throughSeq)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// No baseline yet: the caller seeds the document from records.data.
	case err != nil:
		if _, mapped := db.One("text_crdt", out, err); mapped != nil {
			return textState{}, mapped
		}
	default:
		out.Found = true
		out.State, out.StateVector, out.ThroughSeq = state, stateVector, throughSeq
	}
	rows, err := st.pool.Query(ctx,
		"SELECT seq, update FROM text_crdt_updates "+
			"WHERE table_id=$1 AND record_id=$2 AND field_id=$3 AND seq>$4 ORDER BY seq",
		key.TableID, key.RecordID, key.FieldID, out.ThroughSeq)
	if _, mapped := db.One("text_crdt_updates", out, err); mapped != nil {
		return textState{}, mapped
	}
	defer rows.Close()
	updates, err := db.Collect(rows, func(row pgx.Rows) (textDelta, error) {
		var d textDelta
		scanErr := row.Scan(&d.Seq, &d.Update)
		return d, scanErr
	})
	if _, mapped := db.One("text_crdt_updates", out, err); mapped != nil {
		return textState{}, mapped
	}
	out.Updates = updates
	return out, nil
}

// saveText persists one applied update. A document without a persisted baseline
// writes the whole state (it already contains the update) and drops the deltas it
// covers; a document with a baseline appends the delta and folds everything into
// a new baseline when the log crosses the compaction threshold. The append, the
// baseline and the delete run in one transaction, so a crash never leaves a
// baseline that disagrees with its deltas.
//
// It reports whether the log was compacted, which the caller logs and counts.
func (st *store) saveText(ctx context.Context, key textKey, seq int64, update, state, stateVector []byte,
	seeded bool, compact func(updates int, bytes int64) bool, now time.Time) (bool, error) {
	if st.pool == nil {
		return false, nil
	}
	compacted := false
	err := db.InTx(ctx, st.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if seeded {
			if err := upsertTextBaseline(ctx, tx, key, state, stateVector, seq, now); err != nil {
				return err
			}
			_, err := tx.Exec(ctx,
				"DELETE FROM text_crdt_updates WHERE table_id=$1 AND record_id=$2 AND field_id=$3 AND seq<=$4",
				key.TableID, key.RecordID, key.FieldID, seq)
			return err
		}
		if _, err := tx.Exec(ctx,
			"INSERT INTO text_crdt_updates (table_id, record_id, field_id, seq, update, created_at) "+
				"VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING",
			key.TableID, key.RecordID, key.FieldID, seq, update, now); err != nil {
			return err
		}
		var count int
		var bytes int64
		if err := tx.QueryRow(ctx,
			"SELECT count(*), COALESCE(sum(length(update)),0) FROM text_crdt_updates "+
				"WHERE table_id=$1 AND record_id=$2 AND field_id=$3",
			key.TableID, key.RecordID, key.FieldID).Scan(&count, &bytes); err != nil {
			return err
		}
		if !compact(count, bytes) {
			return nil
		}
		if err := upsertTextBaseline(ctx, tx, key, state, stateVector, seq, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			"DELETE FROM text_crdt_updates WHERE table_id=$1 AND record_id=$2 AND field_id=$3 AND seq<=$4",
			key.TableID, key.RecordID, key.FieldID, seq); err != nil {
			return err
		}
		compacted = true
		return nil
	})
	if _, mapped := db.One("text_crdt", compacted, err); mapped != nil {
		return false, mapped
	}
	return compacted, nil
}

// seedText persists a baseline that was built without a write, which is what a
// text_state request does when the cell has no baseline yet: the next update can
// then integrate against the same document the client synced with. It also drops
// the deltas the baseline covers, so text_crdt_updates only ever holds the
// deltas after through_seq.
func (st *store) seedText(ctx context.Context, key textKey, state, stateVector []byte, throughSeq int64, now time.Time) error {
	if st.pool == nil {
		return nil
	}
	err := db.InTx(ctx, st.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := upsertTextBaseline(ctx, tx, key, state, stateVector, throughSeq, now); err != nil {
			return err
		}
		_, execErr := tx.Exec(ctx,
			"DELETE FROM text_crdt_updates WHERE table_id=$1 AND record_id=$2 AND field_id=$3 AND seq<=$4",
			key.TableID, key.RecordID, key.FieldID, throughSeq)
		return execErr
	})
	if _, mapped := db.One("text_crdt", struct{}{}, err); mapped != nil {
		return mapped
	}
	return nil
}

// dropText forgets the document of one cell. A text write that did not go through
// the document (a paragraph-merged collaboration write, a REST update, a restore)
// leaves records.data with a value the document did not produce, so the character
// history must not be used as the baseline of the next merge: the next text op
// seeds a new document from the stored value instead.
func (st *store) dropText(ctx context.Context, key textKey) error {
	if st.pool == nil {
		return nil
	}
	err := db.InTx(ctx, st.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			"DELETE FROM text_crdt WHERE table_id=$1 AND record_id=$2 AND field_id=$3",
			key.TableID, key.RecordID, key.FieldID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			"DELETE FROM text_crdt_updates WHERE table_id=$1 AND record_id=$2 AND field_id=$3",
			key.TableID, key.RecordID, key.FieldID)
		return err
	})
	if _, mapped := db.One("text_crdt", struct{}{}, err); mapped != nil {
		return mapped
	}
	return nil
}

// upsertTextBaseline writes the compacted baseline of one document. The guard on
// through_seq keeps an older snapshot from replacing a newer one.
func upsertTextBaseline(ctx context.Context, q db.Querier, key textKey, state, stateVector []byte, throughSeq int64, now time.Time) error {
	_, err := q.Exec(ctx,
		"INSERT INTO text_crdt (table_id, record_id, field_id, state, state_vector, through_seq, updated_at) "+
			"VALUES ($1,$2,$3,$4,$5,$6,$7) "+
			"ON CONFLICT (table_id, record_id, field_id) DO UPDATE "+
			"SET state=EXCLUDED.state, state_vector=EXCLUDED.state_vector, "+
			"through_seq=EXCLUDED.through_seq, updated_at=EXCLUDED.updated_at "+
			"WHERE text_crdt.through_seq<=EXCLUDED.through_seq",
		key.TableID, key.RecordID, key.FieldID, state, stateVector, throughSeq, now)
	return err
}
