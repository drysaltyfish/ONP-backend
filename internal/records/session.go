package records

import (
	"context"
	"errors"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
)

// writeSession is one write transaction. It owns the locked table, the field
// definitions, the caller's effective authorization and the operations and
// audit entries accumulated so far. Every public write method goes through it,
// which is what makes "one write path" true by construction.
//
// Transaction order (spec.md §5): lock the table row → limits → field
// validation and normalization → unique values → row predicate → change data
// and version → adjust the active record count → allocate the sequence block
// once → append per-cell operations → append audit → complete idempotency →
// commit → broadcast.
type writeSession struct {
	s *Service
	// tx is the write transaction; a preview session has none and reads through
	// q (the pool) instead, which is what makes a dry run unable to write.
	tx pgx.Tx
	// q is the querier of this session: the transaction for a write, the pool
	// for a preview. Every read of the shared write path goes through it.
	q     db.Querier
	table data.Table
	set   fieldSet
	sub   policy.Subject
	desc  policy.Description
	now   time.Time

	requestID string
	// status and payload are the response snapshot stored in the idempotency
	// record inside the transaction.
	status  int
	payload any

	ops    []Operation
	audits []ports.AuditEvent
	// records is the active record count delta applied by the single counter
	// update at commit time.
	records int64
	// autoPool holds the auto numbers reserved for the current batch.
	autoPool []int64

	writable map[string]struct{}
	// capability is the writable-row and writable-field evaluator of this
	// session's authorization view, built on first use by writeCapability: a
	// batch of 1,000 rendered records must not rebuild the field index once per
	// record.
	capability *Writability
	// seqFrom and seqTo are the first and last sequence the transaction
	// allocated; the caller of a bulk write broadcasts them as the range the
	// summary frame stands for.
	seqFrom int64
	seqTo   int64
	// fieldCheck is the prepared database-backed value validation of this
	// transaction (ticket 11 link targets); nil when no field type needs one.
	fieldCheck FieldValueCheck
	// relations is the prepared relation maintenance of this transaction (ticket
	// 02 edge table); nil when the table has no relation field.
	relations RelationMaintenance
	// hints are the broadcast facts of this write (the merge report and the
	// character update of a text cell); the publisher receives them explicitly.
	hints BroadcastHints
	// summary is set by a bulk write (import, table-level restore): the whole
	// transaction speaks to the subscribers through one table_changed frame, so
	// its operations are inserted as suppressed and no per-record audit entry is
	// written. Nil means an ordinary write that broadcasts every operation.
	summary *TableChangedEvent
	// restorePoint is the replayed point of a restore, recorded in its audit
	// entry so an operator can tell which point produced the write.
	restorePoint *restorePoint
}

// runWrite executes fn inside one write transaction and commits it. Any error
// rolls the whole transaction back, including the audit entries.
//
// Authorization, the field permissions and the row predicate are resolved
// before the transaction opens: a transaction holds one pool connection while
// it waits for the table row lock, so issuing a second pool query from inside
// it would deadlock the pool under concurrent writes.
func (s *Service) runWrite(ctx context.Context, tableID string, perm policy.Permission, fn func(*writeSession) error) error {
	sub, table, definitions, desc, err := s.writeContext(ctx, tableID, perm)
	if err != nil {
		return err
	}
	// The database-backed value check is prepared before the transaction opens:
	// it resolves authorization with the pool, which a write transaction holding
	// the table row lock must never do.
	check, err := s.prepareFieldValues(ctx, table, definitions.list)
	if err != nil {
		return err
	}
	relations, err := s.prepareRelations(ctx, table, definitions.list)
	if err != nil {
		return err
	}
	var sess *writeSession
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		locked, err := s.tables.LockTable(ctx, tx, sub.TenantID, tableID)
		if err != nil {
			return err
		}
		fields, err := s.tables.FieldsForTable(ctx, tx, locked.ID)
		if err != nil {
			return err
		}
		set := newFieldSet(fields)
		writable := make(map[string]struct{}, len(desc.WritableFields))
		for _, fieldID := range desc.WritableFields {
			writable[fieldID] = struct{}{}
		}
		session := &writeSession{
			s: s, tx: tx, q: tx, table: locked, set: set, sub: sub, desc: desc, now: s.now(),
			requestID: reqctx.RequestID(ctx), writable: writable, fieldCheck: check,
			relations: relations,
		}
		if err := fn(session); err != nil {
			return err
		}
		sess = session
		return session.commit(ctx)
	})
	if txErr != nil && (errors.Is(txErr, context.Canceled) || errors.Is(txErr, context.DeadlineExceeded)) {
		// A cancelled request is not an internal failure: the transaction was
		// rolled back because the caller (or the job that ran it) went away, and
		// that reason has to survive to the caller.
		return txErr
	}
	if _, err := db.One("record", Record{}, txErr); err != nil {
		return err
	}
	if sess.summary != nil {
		// A bulk write tells the subscribers once, through a summary frame; its
		// per-cell operations were inserted as suppressed.
		sess.publishSummary(ctx)
		return nil
	}
	sess.broadcast(ctx)
	return nil
}

// previewSession resolves one preview write session: it reads through the
// pool, holds no transaction and takes no lock, so the dry run of a record
// create can answer row by row without opening one transaction per row.
//
// The relation maintenance is deliberately not prepared: deriving a relation
// value writes the edge table, and a preview writes nothing. A row predicate
// that reads a relation field is therefore evaluated on the submitted value in
// a preview and on the derived value in a real write (docs/records.md, known
// limits).
func (s *Service) previewSession(ctx context.Context, tableID string, perm policy.Permission) (*writeSession, error) {
	sub, table, set, desc, err := s.writeContext(ctx, tableID, perm)
	if err != nil {
		return nil, err
	}
	check, err := s.prepareFieldValues(ctx, table, set.list)
	if err != nil {
		return nil, err
	}
	return &writeSession{
		s: s, q: s.pool, table: table, set: set, sub: sub, desc: desc, now: s.now(),
		requestID: reqctx.RequestID(ctx), writable: writableSet(desc), fieldCheck: check,
	}, nil
}

// writeContext resolves everything the write path needs before the
// transaction opens: the caller, the active table (whose application is also
// active), the effective authorization and the field permission list.
func (s *Service) writeContext(ctx context.Context, tableID string, perm policy.Permission) (policy.Subject, data.Table, fieldSet, policy.Description, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return policy.Subject{}, data.Table{}, fieldSet{}, policy.Description{}, err
	}
	row, rowErr := tableForRead(ctx, s.pool, sub.TenantID, tableID)
	table, err := db.One("table", row, rowErr)
	if err != nil {
		return policy.Subject{}, data.Table{}, fieldSet{}, policy.Description{}, err
	}
	if err := s.authorize(ctx, sub, table, perm); err != nil {
		return policy.Subject{}, data.Table{}, fieldSet{}, policy.Description{}, err
	}
	listed, listErr := s.tables.FieldsForTable(ctx, s.pool, table.ID)
	fields, err := db.One("field", listed, listErr)
	if err != nil {
		return policy.Subject{}, data.Table{}, fieldSet{}, policy.Description{}, err
	}
	set := newFieldSet(fields)
	desc, err := s.policy.Describe(ctx, sub, recordResource(table), set.IDs())
	if err != nil {
		return policy.Subject{}, data.Table{}, fieldSet{}, policy.Description{}, err
	}
	return sub, table, set, desc, nil
}

// normalizer builds the value normalizer of this session.
func (sess *writeSession) normalizer() *normalizer {
	return &normalizer{
		registry:  sess.s.registry,
		set:       sess.set,
		writable:  sess.writable,
		textLimit: sess.s.textLimit(sess.sub.TenantID),
	}
}

// writeCapability returns the capability evaluator of this session, building it
// on first use. render stamps every payload with it, so the read and write
// responses answer the same question from the same description (ADR-0017).
func (sess *writeSession) writeCapability() Writability {
	if sess.capability == nil {
		built := NewWritability(sess.s.registry, sess.set.list, sess.desc)
		sess.capability = &built
	}
	return *sess.capability
}

// matchesRow reports whether the record falls inside the caller's writable row
// scope. A role without a row predicate grants every row.
func (sess *writeSession) matchesRow(cellData map[string]any) bool {
	return matchesPredicate(sess.s.registry, sess.set.byID, cellData, sess.desc.RowPredicate)
}

// addOp appends one operation with the session defaults filled in.
func (sess *writeSession) addOp(op Operation) {
	op.TenantID = sess.table.TenantID
	op.TableID = sess.table.ID
	op.ActorID = sess.sub.UserID
	op.RequestID = sess.requestID
	op.Broadcast = BroadcastPending
	op.At = sess.now
	sess.ops = append(sess.ops, op)
}

// addAudit appends one record audit entry to be written inside the transaction.
func (sess *writeSession) addAudit(action string, before, after any, recordID string) {
	sess.addAuditResource("record", action, before, after, recordID)
}

// addAuditResource appends one audit entry whose resource type the caller
// names: a restore reports the table it replayed, a record write the record.
func (sess *writeSession) addAuditResource(resourceType, action string, before, after any, resourceID string) {
	sess.audits = append(sess.audits, ports.AuditEvent{
		TenantID:     sess.table.TenantID,
		ActorID:      sess.sub.UserID,
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Before:       before,
		After:        after,
		RequestID:    sess.requestID,
	})
}

// respond records the response snapshot the idempotency key replays.
func (sess *writeSession) respond(status int, payload any) {
	sess.status = status
	sess.payload = payload
}

// commit allocates the sequence block, writes the operations and the audit
// entries and completes the idempotency record inside the caller's transaction;
// committing belongs to db.InTx. The broadcast runs after that commit and never
// changes the write result.
func (sess *writeSession) commit(ctx context.Context) error {
	s := sess.s
	count := int64(len(sess.ops))
	if count > 0 || sess.records != 0 {
		seq, _, err := adjustTableCounters(ctx, sess.tx, sess.table.ID, count, sess.records)
		if err != nil {
			return err
		}
		if count > 0 {
			start := seq - count + 1
			for i := range sess.ops {
				sess.ops[i].Seq = start + int64(i)
			}
			sess.seqFrom = start
			sess.seqTo = seq
		}
	}
	if sess.summary != nil {
		// A suppressed bulk write is never replayed cell by cell, so its
		// operations are stored with their final broadcast state up front.
		for i := range sess.ops {
			sess.ops[i].Broadcast = BroadcastSuppressed
		}
	}
	if err := insertOperations(ctx, sess.tx, sess.ops); err != nil {
		return err
	}
	for _, ev := range sess.audits {
		if err := s.auditor.Record(ctx, sess.tx, ev); err != nil {
			return err
		}
	}
	return idempotency.CompleteJSONInTx(ctx, sess.tx, sess.status, sess.payload)
}

// broadcast delivers the committed operations to the collaboration centre.
// A publisher failure marks the operations failed and raises an alert; it
// never rolls the committed write back (the client catches up through "since").
func (sess *writeSession) broadcast(ctx context.Context) {
	if len(sess.ops) == 0 {
		return
	}
	// The write is committed; recording the broadcast outcome must not depend
	// on the request still being alive.
	bctx := context.WithoutCancel(ctx)
	events := make([]Event, 0, len(sess.ops))
	seqs := make([]int64, 0, len(sess.ops))
	for _, op := range sess.ops {
		events = append(events, eventOf(op))
		seqs = append(seqs, op.Seq)
	}
	status := BroadcastBroadcast
	if err := sess.s.publisher.Publish(bctx, events, sess.hints); err != nil {
		status = BroadcastFailed
		sess.s.log.ErrorContext(bctx, "record broadcast failed",
			"table_id", sess.table.ID, "first_seq", seqs[0], "count", len(seqs), "error", err)
		sess.s.alert.Emit(bctx, ports.AlertEvent{
			TenantID: sess.table.TenantID,
			Level:    "error",
			Source:   "records.broadcast",
			Summary:  "record operations were committed but not broadcast",
			Context: map[string]any{
				"table_id": sess.table.ID, "first_seq": seqs[0], "count": len(seqs),
			},
		})
	}
	if err := markBroadcast(bctx, sess.s.pool, sess.table.ID, seqs, status); err != nil {
		sess.s.log.ErrorContext(bctx, "record broadcast state could not be stored",
			"table_id", sess.table.ID, "status", status, "error", err)
	}
}

// publishSummary delivers the summary frame of a committed bulk write. Like the
// per-cell broadcast it runs after the commit and never changes the write
// result: a failure is logged and alerted, and the client catches up on its next
// read.
func (sess *writeSession) publishSummary(ctx context.Context) {
	publisher, ok := sess.s.publisher.(SummaryPublisher)
	if !ok {
		return
	}
	event := *sess.summary
	if len(sess.ops) > 0 {
		event.SeqFrom = sess.ops[0].Seq
		event.SeqTo = sess.ops[len(sess.ops)-1].Seq
	}
	bctx := context.WithoutCancel(ctx)
	if err := publisher.PublishTableChanged(bctx, event); err != nil {
		sess.s.log.ErrorContext(bctx, "record summary broadcast failed",
			"table_id", sess.table.ID, "reason", event.Reason,
			"records_changed", event.RecordsChanged, "error", err)
		sess.s.alert.Emit(bctx, ports.AlertEvent{
			TenantID: sess.table.TenantID,
			Level:    "error",
			Source:   "records.broadcast",
			Summary:  "a bulk write was committed but its summary frame was not broadcast",
			Context:  map[string]any{"table_id": sess.table.ID, "reason": event.Reason},
		})
	}
}

// eventOf renders one operation as the in-process broadcast payload.
func eventOf(op Operation) Event {
	return Event{
		TableID: op.TableID, Seq: op.Seq, Kind: op.Kind, RecordID: op.RecordID,
		FieldID: op.FieldID, Value: op.After, Before: op.Before,
		Version: op.ResultVersion, ActorID: op.ActorID, ClientOpID: op.ClientOpID,
		Overwritten: op.Overwritten, At: op.At,
	}
}
