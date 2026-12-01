package records

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/policy"
)

// RestoreRecordLimit is how many records one table-level restore may change.
// The specification fixes the number (M2 D3.6): a restore is a single
// transaction, and the bound is what keeps that transaction small enough to
// finish or roll back as a whole.
const RestoreRecordLimit = 10_000

// RestoreReason is the reason a restore reports in its table_changed summary
// frame; an import reports "import" through the same frame type.
const RestoreReason = "restore"

// Warning codes of a replay that refused to write a field back.
const (
	// RestoreFieldDeleted: the field was deleted after the target point.
	RestoreFieldDeleted = "field.deleted"
	// RestoreFieldReadOnly: the field is server-assigned (time, actor, auto id).
	RestoreFieldReadOnly = "field.readonly"
	// RestoreFieldForbidden: the caller may not write the field.
	RestoreFieldForbidden = "field.forbidden"
	// RestoreFieldRequired: the target value is empty and the field is required.
	RestoreFieldRequired = "field.required"
	// RestoreFieldInvalid: the historical value is invalid for the field as it
	// is now defined (its type changed, or a limit shrank since).
	RestoreFieldInvalid = "field.invalid"
	// RestoreHistoryIncomplete: the operations needed to answer for the cells of
	// this record were removed by the retention purge, so a replay leaves the
	// whole record alone instead of reading "no retained write" as "empty".
	RestoreHistoryIncomplete = "history.incomplete"
)

// RestoreWarning names one field a replay did not write back, and why. A
// warning is not an error: the rest of the record (or table) is restored and
// the client is told which cells it has to fix by hand.
type RestoreWarning struct {
	Code     string `json:"code"`
	RecordID string `json:"record_id,omitempty"`
	FieldID  string `json:"field_id,omitempty"`
	Message  string `json:"message"`
}

// RestoreInput is one restore request: the point of the operation log to replay
// to. Exactly one of ToSeq and ToTime is set. RecordIDs narrows a table-level
// restore to a subset of its records.
type RestoreInput struct {
	ToSeq     *int64
	ToTime    *time.Time
	RecordIDs []string
}

// RestoreRequest is the JSON body of both restore endpoints.
type RestoreRequest struct {
	ToSeq     *int64     `json:"to_seq"`
	ToTime    *time.Time `json:"to_time"`
	RecordIDs []string   `json:"record_ids"`
}

// input converts the wire body into the service input.
func (in RestoreRequest) input() RestoreInput {
	return RestoreInput{ToSeq: in.ToSeq, ToTime: in.ToTime, RecordIDs: in.RecordIDs}
}

// RecordRestoreResult is the outcome of one record-level restore.
type RecordRestoreResult struct {
	Record   Record
	Changed  int
	SeqFrom  int64
	SeqTo    int64
	Warnings []RestoreWarning
}

// RecordRestoreResponse is the 200 body of the record-level restore: the record
// as the write endpoints return it, plus the fields the replay skipped.
type RecordRestoreResponse struct {
	Record
	Warnings []RestoreWarning `json:"warnings,omitempty"`
}

// TableRestorePlan is the pre-flight answer of a table-level restore: how many
// records the replay would change. It is what decides the 10,000 limit before
// a job is queued.
type TableRestorePlan struct {
	Records int
}

// TableRestoreResult is the outcome of one table-level restore.
type TableRestoreResult struct {
	RecordsChanged int
	FieldsChanged  int
	SeqFrom        int64
	SeqTo          int64
	Warnings       []RestoreWarning
	// WarningTotal counts every skipped field; Warnings keeps at most
	// restoreWarningLimit of them so a job result never grows with the table.
	WarningTotal int
}

// restoreWarningLimit bounds the warnings a restore reports. A table restore
// of 10,000 records may skip a cell on every one of them; the job result still
// has to stay a summary, and WarningTotal reports the real count.
const restoreWarningLimit = 100

// JobResult renders the restore as the job result of a table_restore job.
func (r TableRestoreResult) JobResult() map[string]any {
	out := map[string]any{
		"records_changed": r.RecordsChanged,
		"fields_changed":  r.FieldsChanged,
		"seq_from":        r.SeqFrom,
		"seq_to":          r.SeqTo,
		"warnings":        r.Warnings,
		"warning_count":   r.WarningTotal,
	}
	return out
}

// RestoreProgress reports the progress of one table restore: how many of the
// records were replayed. A non-nil error aborts the restore and rolls its
// transaction back, which is how a cancelled attempt stops.
type RestoreProgress func(done, total int) error

// TableChangedEvent is the summary of one bulk write. Bulk writes (import,
// table-level restore) suppress their per-cell operations, so the subscribers
// learn the effect through one frame instead of a replay they never saw.
type TableChangedEvent struct {
	TableID        string
	Reason         string
	RecordsChanged int
	SeqFrom        int64
	SeqTo          int64
	ActorID        string
	At             time.Time
}

// SummaryPublisher is the optional publisher seam for summary frames. The
// collaboration channel implements it next to Publisher; a publisher that does
// not (the M1 no-op) simply drops the summary.
type SummaryPublisher interface {
	PublishTableChanged(ctx context.Context, ev TableChangedEvent) error
}

// JobService is the asynchronous task seam of the record slice. A table-level
// restore is queued as a table_restore job and executed by its worker.
type JobService interface {
	Submit(ctx context.Context, in jobs.SubmitInput) (jobs.Job, error)
}

// SetJobs installs the job framework after composition. A nil service makes a
// table-level restore a 500: the endpoint exists but cannot queue anything.
func (s *Service) SetJobs(j JobService) {
	if j != nil {
		s.jobs = j
	}
}

// restorePoint is the resolved point of one replay: either a sequence or an
// instant. The instant form is inclusive, so a target equal to a write time
// replays that write.
type restorePoint struct {
	seq    int64
	at     time.Time
	byTime bool
}

// restoreScope is everything one replay decides with: the table, its fields,
// the caller description and the writable field set it produces.
type restoreScope struct {
	table     data.Table
	set       fieldSet
	desc      policy.Description
	writable  map[string]struct{}
	textLimit int64
}

// scope is the replay view of an open write session.
func (sess *writeSession) scope() restoreScope {
	return restoreScope{
		table: sess.table, set: sess.set, desc: sess.desc, writable: sess.writable,
		textLimit: sess.s.textLimit(sess.sub.TenantID),
	}
}

// RecordRestore replays one record to a point of its history and writes the
// difference back as new cell writes. The record keeps its identity: the
// version is bumped once, and the restored cells appear in the history as a new
// write by the caller.
func (s *Service) RecordRestore(ctx context.Context, recordID string, in RestoreInput) (RecordRestoreResult, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return RecordRestoreResult{}, err
	}
	tableID, err := recordTableID(ctx, s.pool, sub.TenantID, recordID)
	if err != nil {
		return RecordRestoreResult{}, err
	}
	table, err := s.restoreTable(ctx, tableID, policy.PermRecordUpdate)
	if err != nil {
		return RecordRestoreResult{}, err
	}
	point, err := s.restorePointOf(ctx, table, in)
	if err != nil {
		return RecordRestoreResult{}, err
	}
	var (
		out      RecordRestoreResult
		captured *writeSession
	)
	// The window is resolved before the transaction opens: it reads through the
	// pool, which a write transaction holding the table row lock must not do.
	err = s.runWrite(ctx, tableID, policy.PermRecordUpdate, func(sess *writeSession) error {
		captured = sess
		sess.restorePoint = &point
		record, warnings, changed, err := sess.replayRecord(ctx, recordID, point, in)
		if err != nil {
			return err
		}
		out.Record = sess.render(record)
		out.Changed = len(changed)
		out.Warnings = warnings
		if len(changed) > 0 {
			sess.summary = &TableChangedEvent{
				TableID: sess.table.ID, Reason: RestoreReason, RecordsChanged: 1,
				ActorID: sess.sub.UserID, At: sess.now,
			}
		}
		sess.respond(http.StatusOK, out.Record)
		return nil
	})
	if err != nil {
		return RecordRestoreResult{}, err
	}
	if len(captured.ops) > 0 {
		out.SeqFrom = captured.ops[0].Seq
		out.SeqTo = captured.ops[len(captured.ops)-1].Seq
	}
	return out, nil
}

// PlanTableRestore answers how many records a table-level restore would change,
// and rejects a target outside the retained window. The endpoint calls it before
// queuing the job so the 10,000 limit is a synchronous 422 instead of a failed
// job.
func (s *Service) PlanTableRestore(ctx context.Context, tableID string, in RestoreInput) (TableRestorePlan, error) {
	sub, table, set, desc, err := s.writeContext(ctx, tableID, policy.PermTableManage)
	if err != nil {
		return TableRestorePlan{}, err
	}
	point, err := s.restorePointOf(ctx, table, in)
	if err != nil {
		return TableRestorePlan{}, err
	}
	scope := restoreScope{
		table: table, set: set, desc: desc, writable: writableSet(desc),
		textLimit: s.textLimit(sub.TenantID),
	}
	records, err := restoreRecordsOf(ctx, s.pool, table.TenantID, table.ID, in.RecordIDs)
	if err != nil {
		return TableRestorePlan{}, err
	}
	replay, err := replayStates(ctx, s.pool, table.ID, point, in.RecordIDs)
	if err != nil {
		return TableRestorePlan{}, err
	}
	histories, err := recordHistories(ctx, s.pool, table.ID, in.RecordIDs)
	if err != nil {
		return TableRestorePlan{}, err
	}
	plan := TableRestorePlan{}
	for _, record := range records {
		if !matchesPredicate(s.registry, set.byID, record.Data, desc.RowPredicate) {
			continue
		}
		changed, _, err := s.replayChanges(ctx, s.pool, scope, record, replay[record.ID], histories[record.ID])
		if err != nil {
			return TableRestorePlan{}, err
		}
		if len(changed) > 0 {
			plan.Records++
		}
	}
	if plan.Records > RestoreRecordLimit {
		return plan, errRestoreRecords(plan.Records)
	}
	return plan, nil
}

// SubmitTableRestore checks the plan and queues the restore as a table_restore
// job. The job carries the target, not the plan: the worker resolves the
// affected records again inside its own transaction.
func (s *Service) SubmitTableRestore(ctx context.Context, tableID string, in RestoreInput) (jobs.Job, error) {
	if s.jobs == nil {
		return jobs.Job{}, errs.Internal(errors.New("records: job service is not configured"))
	}
	if _, err := s.PlanTableRestore(ctx, tableID, in); err != nil {
		return jobs.Job{}, err
	}
	return s.jobs.Submit(ctx, jobs.SubmitInput{
		Type:   jobs.KindTableRestore,
		Params: in.params(tableID),
	})
}

// TableRestore replays a whole table to a point of its history in one
// transaction. Every changed record gets one new cell write per changed field,
// the operations are inserted as suppressed and one summary frame is published
// after the commit. A cancelled attempt (progress returns an error, or ctx is
// cancelled between records) rolls the whole transaction back.
func (s *Service) TableRestore(ctx context.Context, tableID string, in RestoreInput, progress RestoreProgress) (TableRestoreResult, error) {
	table, err := s.restoreTable(ctx, tableID, policy.PermTableManage)
	if err != nil {
		return TableRestoreResult{}, err
	}
	point, err := s.restorePointOf(ctx, table, in)
	if err != nil {
		return TableRestoreResult{}, err
	}
	var (
		out      TableRestoreResult
		captured *writeSession
	)
	err = s.runWrite(ctx, tableID, policy.PermTableManage, func(sess *writeSession) error {
		captured = sess
		sess.restorePoint = &point
		result, err := sess.restoreAll(ctx, point, in, progress)
		if err != nil {
			return err
		}
		out = result
		sess.respond(http.StatusAccepted, nil)
		return nil
	})
	if err != nil {
		return TableRestoreResult{}, err
	}
	if len(captured.ops) > 0 {
		out.SeqFrom = captured.ops[0].Seq
		out.SeqTo = captured.ops[len(captured.ops)-1].Seq
	}
	return out, nil
}

// restoreTable resolves the table of one restore with the permission the
// endpoint demands. A table of another tenant or a deleted one stays a 404 and
// a denied call keeps its own 403, exactly like the write path.
func (s *Service) restoreTable(ctx context.Context, tableID string, perm policy.Permission) (data.Table, error) {
	_, table, _, _, err := s.writeContext(ctx, tableID, perm)
	if err != nil {
		return data.Table{}, err
	}
	return table, nil
}

// restorePointOf resolves the replay point and checks it against the retained
// window. A point older than the window is the 422 validation.history_unavailable
// of the specification, with the earliest restorable point in its details; a
// point ahead of the table is a plain validation failure.
func (s *Service) restorePointOf(ctx context.Context, table data.Table, in RestoreInput) (restorePoint, error) {
	if (in.ToSeq == nil) == (in.ToTime == nil) {
		return restorePoint{}, errValidation("exactly one of to_seq or to_time is required", []map[string]any{
			fieldDiagnostic("to_seq", "provide exactly one of to_seq or to_time"),
		})
	}
	if in.RecordIDs != nil && len(in.RecordIDs) == 0 {
		// An empty list would replay nothing; that is a client mistake, not an
		// empty restore.
		return restorePoint{}, errValidation("record_ids must not be empty", []map[string]any{
			fieldDiagnostic("record_ids", "must name at least one record"),
		})
	}
	window, err := s.historyWindowOf(ctx, table.TenantID, table.ID)
	if err != nil {
		return restorePoint{}, err
	}
	if in.ToTime != nil {
		at := in.ToTime.UTC()
		if at.Before(window.EarliestAt) {
			return restorePoint{}, errHistoryUnavailable(window)
		}
		return restorePoint{at: at, byTime: true}, nil
	}
	seq := *in.ToSeq
	if seq < 1 {
		return restorePoint{}, errValidation("to_seq must be a positive integer", []map[string]any{
			fieldDiagnostic("to_seq", "must be a positive integer"),
		})
	}
	if seq > table.Seq {
		return restorePoint{}, errValidation("to_seq is ahead of the table", []map[string]any{
			fieldDiagnostic("to_seq", "must not exceed the table sequence"),
		})
	}
	if seq < window.EarliestSeq {
		return restorePoint{}, errHistoryUnavailable(window)
	}
	return restorePoint{seq: seq}, nil
}

// restoreOne replays one locked record inside an open write session.
func (sess *writeSession) replayRecord(ctx context.Context, recordID string, point restorePoint, in RestoreInput) (Record, []RestoreWarning, map[string]any, error) {
	row, rowErr := recordForUpdate(ctx, sess.tx, sess.table.TenantID, sess.table.ID, recordID, false)
	record, err := db.One("record", row, rowErr)
	if err != nil {
		return Record{}, nil, nil, err
	}
	if !sess.matchesRow(record.Data) {
		return Record{}, nil, nil, errRowForbidden()
	}
	replay, err := replayStates(ctx, sess.q, sess.table.ID, point, []string{recordID})
	if err != nil {
		return Record{}, nil, nil, err
	}
	histories, err := recordHistories(ctx, sess.q, sess.table.ID, []string{recordID})
	if err != nil {
		return Record{}, nil, nil, err
	}
	changed, warnings, err := sess.s.replayChanges(ctx, sess.q, sess.scope(), record, replay[recordID], histories[recordID])
	if err != nil {
		return Record{}, nil, nil, err
	}
	if len(changed) == 0 {
		return record, warnings, changed, nil
	}
	restored, oldVersion, err := sess.writeRestore(ctx, record, changed)
	if err != nil {
		return Record{}, nil, nil, err
	}
	sess.addRestoreAudit("record", restored.ID, oldVersion, restored.Version, changed, nil)
	return restored, warnings, changed, nil
}

// restoreAll replays every record of the table inside one write session, in id
// order, reporting progress by record.
func (sess *writeSession) restoreAll(ctx context.Context, point restorePoint, in RestoreInput, progress RestoreProgress) (TableRestoreResult, error) {
	records, err := restoreRecordsOf(ctx, sess.tx, sess.table.TenantID, sess.table.ID, in.RecordIDs)
	if err != nil {
		return TableRestoreResult{}, err
	}
	replay, err := replayStates(ctx, sess.q, sess.table.ID, point, in.RecordIDs)
	if err != nil {
		return TableRestoreResult{}, err
	}
	histories, err := recordHistories(ctx, sess.q, sess.table.ID, in.RecordIDs)
	if err != nil {
		return TableRestoreResult{}, err
	}
	scope := sess.scope()
	result := TableRestoreResult{}
	for index, record := range records {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if err := sess.restoreAllOne(ctx, scope, record, replay[record.ID], histories[record.ID], &result); err != nil {
			return result, err
		}
		if progress != nil {
			if err := progress(index+1, len(records)); err != nil {
				return result, err
			}
		}
	}
	if result.RecordsChanged > 0 {
		sess.summary = &TableChangedEvent{
			TableID: sess.table.ID, Reason: RestoreReason,
			RecordsChanged: result.RecordsChanged, ActorID: sess.sub.UserID, At: sess.now,
		}
	}
	sess.addRestoreAudit("table", sess.table.ID, 0, 0, nil, &result)
	return result, nil
}

// restoreAllOne replays one record of a table restore and accumulates its
// outcome.
func (sess *writeSession) restoreAllOne(ctx context.Context, scope restoreScope, record Record, state map[string]any, history historySpan, result *TableRestoreResult) error {
	if !matchesPredicate(sess.s.registry, scope.set.byID, record.Data, scope.desc.RowPredicate) {
		return nil
	}
	changed, warnings, err := sess.s.replayChanges(ctx, sess.q, scope, record, state, history)
	if err != nil {
		return err
	}
	sess.collectWarnings(result, record.ID, warnings)
	if len(changed) == 0 {
		return nil
	}
	if _, _, err := sess.writeRestore(ctx, record, changed); err != nil {
		return err
	}
	result.RecordsChanged++
	result.FieldsChanged += len(changed)
	return nil
}

// collectWarnings records the skipped fields of one record, keeping the list
// bounded while still counting every one of them.
func (sess *writeSession) collectWarnings(result *TableRestoreResult, recordID string, warnings []RestoreWarning) {
	for _, warning := range warnings {
		warning.RecordID = recordID
		result.WarningTotal++
		if len(result.Warnings) < restoreWarningLimit {
			result.Warnings = append(result.Warnings, warning)
		}
	}
}

// writeRestore applies one replay to one record: validation, the row predicate,
// unique values, the relation maintenance, a single version bump and one
// operation per changed cell.
func (sess *writeSession) writeRestore(ctx context.Context, record Record, changed map[string]any) (Record, int64, error) {
	submitted := make(map[string]any, len(changed))
	for fieldID := range changed {
		submitted[fieldID] = changed[fieldID]
	}
	// A restored cell is a write like any other: a link target that no longer
	// exists must fail it instead of storing a dangling value.
	if err := sess.validateFieldValues(ctx, submitted); err != nil {
		return Record{}, 0, err
	}
	derived, err := sess.maintainRelations(ctx, record.ID, submitted)
	if err != nil {
		return Record{}, 0, err
	}
	for fieldID, value := range derived {
		if _, touched := changed[fieldID]; !touched {
			continue
		}
		changed[fieldID] = value
		submitted[fieldID] = value
	}
	previous := make(map[string]any, len(changed))
	merged := make(map[string]any, len(record.Data)+len(changed))
	for fieldID, value := range record.Data {
		merged[fieldID] = value
	}
	for fieldID, value := range changed {
		previous[fieldID] = merged[fieldID]
		if value == nil {
			delete(merged, fieldID)
			continue
		}
		merged[fieldID] = value
	}
	if !sess.matchesRow(merged) {
		return Record{}, 0, errRowForbidden()
	}
	if err := sess.applyUnique(ctx, record.ID, submitted); err != nil {
		return Record{}, 0, err
	}
	oldVersion := record.Version
	record.Version = oldVersion + 1
	record.Data = merged
	record.UpdatedAt = sess.now
	actor := sess.sub.UserID
	record.UpdatedBy = &actor
	sess.injectUpdateValues(record.Data)
	if err := updateRecordRow(ctx, sess.tx, record); err != nil {
		return Record{}, 0, err
	}
	// seam: 恢复也是一次记录写入（spec D7.3 把「恢复」列入搜索索引维护点），
	// 所以它和其余写路径一样在同一事务内重建派生索引。
	if err := sess.maintainSearchIndex(ctx, record); err != nil {
		return Record{}, 0, err
	}
	for _, fieldID := range sortedKeys(changed) {
		sess.addOp(Operation{
			RecordID: record.ID, FieldID: fieldID, BaseVersion: oldVersion, ResultVersion: record.Version,
			Kind: OpCellWrite, Before: previous[fieldID], After: changed[fieldID],
		})
	}
	return record, oldVersion, nil
}

// replayChanges computes the cells one replay would change on one record: the
// union of the fields holding a current value and the fields the replay has a
// target value for, minus the ones already equal. Fields the replay cannot
// write are returned as warnings instead of failing the whole restore.
//
// A record whose retained operations no longer cover its history is skipped
// whole and reported as RestoreHistoryIncomplete: the replay cannot tell "the
// cell was empty at the target point" from "the write that set it was purged",
// and guessing empty is how a restore clears a record nobody touched.
func (s *Service) replayChanges(ctx context.Context, q db.Querier, scope restoreScope, record Record, state map[string]any, history historySpan) (map[string]any, []RestoreWarning, error) {
	if !history.completeSince(s.historyCutoff(scope.table.TenantID)) {
		if !s.holdsRestorableCells(scope, record.Data) {
			// Nothing the replay could clear: skipping is not worth a warning.
			return nil, nil, nil
		}
		return nil, []RestoreWarning{restoreWarning("", RestoreHistoryIncomplete,
			"the retained history of this record is incomplete, so its cells are left unchanged")}, nil
	}
	writes := make(map[string]any, len(record.Data)+len(state))
	for fieldID := range record.Data {
		field, known := scope.set.byID[fieldID]
		if !known || field.System || s.registry.IsServerAssigned(field.Type) {
			// A server-assigned cell is never part of a replay: it is neither
			// restorable nor worth a warning when the current record holds one.
			continue
		}
		writes[fieldID] = nil
	}
	for fieldID, value := range state {
		writes[fieldID] = value
	}
	if len(writes) == 0 {
		return nil, nil, nil
	}
	normalized, err := (&normalizer{
		registry: s.registry, set: scope.set, writable: scope.writable, textLimit: scope.textLimit,
	}).normalize(ctx, q, scope.table.TenantID, writes)
	if err != nil {
		return nil, nil, err
	}
	var warnings []RestoreWarning
	for _, fieldID := range sortedCopy(normalized.ReadOnly) {
		warnings = append(warnings, restoreWarning(fieldID, RestoreFieldReadOnly,
			"server-assigned fields are not restorable"))
	}
	for _, fieldID := range sortedCopy(normalized.Forbidden) {
		warnings = append(warnings, restoreWarning(fieldID, RestoreFieldForbidden,
			"the caller may not write this field"))
	}
	for _, diagnostic := range normalized.Diagnostics {
		fieldID, _ := diagnostic["field"].(string)
		if _, known := scope.set.byID[fieldID]; !known {
			warnings = append(warnings, restoreWarning(fieldID, RestoreFieldDeleted,
				"the field no longer exists"))
			continue
		}
		reason, _ := diagnostic["reason"].(string)
		warnings = append(warnings, restoreWarning(fieldID, RestoreFieldInvalid, reason))
	}
	changed := make(map[string]any, len(normalized.Values))
	for fieldID, value := range normalized.Values {
		field := scope.set.byID[fieldID]
		current, had := record.Data[fieldID]
		if !had {
			current = nil
		}
		if valuesEqual(s.registry, field, current, value) {
			continue
		}
		if value == nil && field.Required {
			warnings = append(warnings, restoreWarning(fieldID, RestoreFieldRequired,
				"the field is required and cannot be cleared"))
			continue
		}
		changed[fieldID] = value
	}
	sortRestoreWarnings(warnings)
	return changed, warnings, nil
}

// holdsRestorableCells reports whether one record holds a value a replay would
// otherwise clear: a client-writable cell that is not empty. A record without
// one cannot be damaged by an incomplete history, so it is skipped silently.
func (s *Service) holdsRestorableCells(scope restoreScope, data map[string]any) bool {
	for fieldID, value := range data {
		field, known := scope.set.byID[fieldID]
		if !known || field.System || s.registry.IsServerAssigned(field.Type) {
			continue
		}
		if !isEmptyValue(value) {
			return true
		}
	}
	return false
}

// restoreWarning builds one warning entry.
func restoreWarning(fieldID, code, message string) RestoreWarning {
	return RestoreWarning{Code: code, FieldID: fieldID, Message: message}
}

// sortRestoreWarnings orders the warnings of one record deterministically.
func sortRestoreWarnings(warnings []RestoreWarning) {
	sort.Slice(warnings, func(i, j int) bool {
		if warnings[i].FieldID != warnings[j].FieldID {
			return warnings[i].FieldID < warnings[j].FieldID
		}
		return warnings[i].Code < warnings[j].Code
	})
}

// writableSet is the writable field set of one description.
func writableSet(desc policy.Description) map[string]struct{} {
	writable := make(map[string]struct{}, len(desc.WritableFields))
	for _, fieldID := range desc.WritableFields {
		writable[fieldID] = struct{}{}
	}
	return writable
}

// params renders the job parameters of one table restore.
func (in RestoreInput) params(tableID string) map[string]any {
	out := map[string]any{"table_id": tableID}
	if in.ToSeq != nil {
		out["to_seq"] = *in.ToSeq
	}
	if in.ToTime != nil {
		out["to_time"] = in.ToTime.UTC().Format(time.RFC3339Nano)
	}
	if len(in.RecordIDs) > 0 {
		out["record_ids"] = in.RecordIDs
	}
	return out
}

// ParseRestoreParams reads the parameters of a table_restore job. The framework
// stores them as jsonb, so numbers come back as float64 and the target time as
// an RFC 3339 string.
func ParseRestoreParams(params map[string]any) (RestoreInput, error) {
	in := RestoreInput{}
	if raw, ok := params["to_seq"]; ok && raw != nil {
		seq, err := int64Param(raw)
		if err != nil {
			return RestoreInput{}, errValidation("to_seq must be an integer", []map[string]any{
				fieldDiagnostic("to_seq", "must be an integer"),
			})
		}
		in.ToSeq = &seq
	}
	if raw, ok := params["to_time"]; ok && raw != nil {
		text, ok := raw.(string)
		if !ok {
			return RestoreInput{}, errValidation("to_time must be an RFC 3339 timestamp", []map[string]any{
				fieldDiagnostic("to_time", "must be an RFC 3339 timestamp"),
			})
		}
		at, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return RestoreInput{}, errValidation("to_time must be an RFC 3339 timestamp", []map[string]any{
				fieldDiagnostic("to_time", "must be an RFC 3339 timestamp"),
			})
		}
		in.ToTime = &at
	}
	if raw, ok := params["record_ids"]; ok && raw != nil {
		ids, ok := raw.([]any)
		if !ok {
			return RestoreInput{}, errValidation("record_ids must be an array", []map[string]any{
				fieldDiagnostic("record_ids", "must be an array"),
			})
		}
		for _, id := range ids {
			text, ok := id.(string)
			if !ok || text == "" {
				return RestoreInput{}, errValidation("record_ids must be an array of ids", []map[string]any{
					fieldDiagnostic("record_ids", "must be an array of ids"),
				})
			}
			in.RecordIDs = append(in.RecordIDs, text)
		}
	}
	return in, nil
}

// int64Param reads an integer job parameter of any of the shapes jsonb decoding
// produces.
func int64Param(raw any) (int64, error) {
	switch value := raw.(type) {
	case float64:
		if value != float64(int64(value)) {
			return 0, errs.Invalid("not an integer")
		}
		return int64(value), nil
	case int64:
		return value, nil
	case int:
		return int64(value), nil
	case json.Number:
		return value.Int64()
	default:
		return 0, errs.Invalid("not an integer")
	}
}

// errRestoreRecords rejects a restore that would change too many records.
func errRestoreRecords(current int) *errs.Error {
	e := errs.New("limit.restore_records_exceeded", http.StatusUnprocessableEntity,
		"the restore would change too many records")
	e.Details = map[string]any{
		"resource": "limit.restore_records", "current": current, "limit": RestoreRecordLimit,
	}
	return e
}

// addRestoreAudit appends the history.restore audit entry of one restore. The
// audited resource is always the table (a restore replays the cells of one of
// its rows or of all of them), so the entry names the table and the scope tells
// a record restore from a table restore.
func (sess *writeSession) addRestoreAudit(scope, recordID string, oldVersion, newVersion int64, changed map[string]any, table *TableRestoreResult) {
	before := map[string]any{"table_id": sess.table.ID, "scope": scope}
	after := map[string]any{"table_id": sess.table.ID, "scope": scope}
	if sess.restorePoint != nil {
		if sess.restorePoint.byTime {
			after["target_time"] = sess.restorePoint.at.Format(time.RFC3339Nano)
		} else {
			after["target_seq"] = sess.restorePoint.seq
		}
	}
	if scope == "record" {
		before["record_id"] = recordID
		after["record_id"] = recordID
		before["version"] = oldVersion
		after["version"] = newVersion
		after["fields"] = sortedKeys(changed)
	} else {
		after["records_changed"] = table.RecordsChanged
		after["fields_changed"] = table.FieldsChanged
		after["warning_count"] = table.WarningTotal
	}
	sess.addAuditResource("table", "history.restore", before, after, sess.table.ID)
}
