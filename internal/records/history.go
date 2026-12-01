package records

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/jackc/pgx/v5"
)

// HistoryEntry is one row of the operations log as the history endpoints return
// it: who changed what, from which value to which value, inside which write. A
// record-level event (delete, restore) carries no field id.
type HistoryEntry struct {
	Seq       int64     `json:"seq"`
	RecordID  string    `json:"record_id"`
	FieldID   string    `json:"field_id,omitempty"`
	ActorID   string    `json:"actor_id"`
	Kind      string    `json:"kind"`
	Before    any       `json:"before"`
	After     any       `json:"after"`
	RequestID string    `json:"request_id"`
	At        time.Time `json:"at"`
}

// HistoryQuery filters one history read. A zero From means no client narrowing:
// the retention cutoff is always applied as the lower bound by the service. To,
// ActorID and RecordID are optional narrowings.
type HistoryQuery struct {
	From     time.Time
	To       *time.Time
	ActorID  string
	RecordID string
	Limit    int
	Offset   int
}

// RecordHistory is the record-level history response. It is an items-only page
// (x-pagination: none) plus the fields the caller may not read: those entries
// are omitted entirely, so their old and new values never leave the server.
type RecordHistory struct {
	pagination.Page[HistoryEntry]
	FieldsOmitted []string `json:"fields_omitted,omitempty"`
}

// TableHistory is the table-level history response: an offset page plus the
// fields the caller may not read.
type TableHistory struct {
	pagination.Page[HistoryEntry]
	FieldsOmitted []string `json:"fields_omitted,omitempty"`
}

// RecordHistory reads the field-level history of one record. The caller must be
// able to read the record: a record outside the read scope is a 404, exactly
// like the record read path, so history never becomes an existence oracle.
func (s *Service) RecordHistory(ctx context.Context, recordID string, query HistoryQuery) (RecordHistory, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return RecordHistory{}, err
	}
	tableID, err := recordTableID(ctx, s.pool, sub.TenantID, recordID)
	if err != nil {
		return RecordHistory{}, err
	}
	scope, err := s.ReadScope(ctx, tableID)
	if err != nil {
		return RecordHistory{}, err
	}
	row, rowErr := recordByID(ctx, s.pool, sub.TenantID, tableID, recordID, true)
	record, err := db.One("record", row, rowErr)
	if err != nil {
		return RecordHistory{}, err
	}
	if !matchesPredicate(s.registry, newFieldSet(scope.Fields).byID, record.Data, scope.Desc.RowPredicate) {
		return RecordHistory{}, errs.NotFound("record")
	}
	filter := historyFilter{tableID: scope.Table.ID, recordID: recordID, actorID: query.ActorID,
		from: historyFrom(query.From, s.historyCutoff(scope.Table.TenantID)), to: query.To}
	entries, _, err := readHistory(ctx, s.pool, filter, query.Limit, 0)
	if err != nil {
		return RecordHistory{}, err
	}
	kept, omitted := trimHistory(scope, entries)
	return RecordHistory{Page: pagination.NewItemsPage(kept), FieldsOmitted: omitted}, nil
}

// TableHistory reads the operation log of one table. The row predicate is
// applied to the records the entries belong to: an entry of a row outside the
// caller's read scope is never returned, and neither is its value.
func (s *Service) TableHistory(ctx context.Context, tableID string, query HistoryQuery) (TableHistory, error) {
	scope, err := s.ReadScope(ctx, tableID)
	if err != nil {
		return TableHistory{}, err
	}
	visible, err := s.visibleRecordIDs(ctx, s.pool, scope)
	if err != nil {
		return TableHistory{}, err
	}
	filter := historyFilter{
		tableID: scope.Table.ID, recordID: query.RecordID, actorID: query.ActorID,
		from: historyFrom(query.From, s.historyCutoff(scope.Table.TenantID)), to: query.To,
		recordIDs: visible,
	}
	entries, total, err := readHistory(ctx, s.pool, filter, query.Limit, query.Offset)
	if err != nil {
		return TableHistory{}, err
	}
	kept, omitted := trimHistory(scope, entries)
	return TableHistory{Page: pagination.NewOffsetPage(kept, total), FieldsOmitted: omitted}, nil
}

// historyFrom resolves the lower time bound of one read: the retention cutoff
// always applies, and a later from narrows it further. An older from is clamped
// instead of rejected, so a client asking for "everything" still gets the
// retained window rather than an error.
func historyFrom(from, cutoff time.Time) time.Time {
	if from.After(cutoff) {
		return from
	}
	return cutoff
}

// trimHistory drops the entries of fields the caller may not read and reports
// which fields it withheld, in field id order.
func trimHistory(scope ReadScope, entries []HistoryEntry) ([]HistoryEntry, []string) {
	readable := make(map[string]struct{}, len(scope.Desc.ReadableFields))
	for _, fieldID := range scope.Desc.ReadableFields {
		readable[fieldID] = struct{}{}
	}
	out := make([]HistoryEntry, 0, len(entries))
	omitted := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	for _, entry := range entries {
		if entry.FieldID != "" {
			if _, ok := readable[entry.FieldID]; !ok {
				if _, dup := seen[entry.FieldID]; !dup {
					seen[entry.FieldID] = struct{}{}
					omitted = append(omitted, entry.FieldID)
				}
				continue
			}
		}
		out = append(out, entry)
	}
	sort.Strings(omitted)
	return out, omitted
}

// recordTableID resolves the table of one record of the caller tenant. A
// soft-deleted record still has history, so the lookup includes it; a record
// that never existed or belongs to another tenant is a 404.
func recordTableID(ctx context.Context, q db.Querier, tenantID, recordID string) (string, error) {
	var tableID string
	err := q.QueryRow(ctx, "SELECT table_id FROM records WHERE id=$1 AND tenant_id=$2", recordID, tenantID).Scan(&tableID)
	if _, err := db.One("record", tableID, err); err != nil {
		return "", err
	}
	return tableID, nil
}

// visibleRecordIDs resolves the rows of one read scope. A scope without a row
// predicate resolves no IDs at all: the filter stays empty and the history query
// is not narrowed.
//
// The predicate is interpreted in process, by the same interpreter the write
// path uses, so a scoped caller never sees an entry of a row it could not read.
// The cost is one pass over the table's active rows, which is why an unscoped
// caller never pays it.
func (s *Service) visibleRecordIDs(ctx context.Context, q db.Querier, scope ReadScope) ([]string, error) {
	if len(scope.Desc.RowPredicate) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, "SELECT id, data FROM records WHERE table_id=$1 AND tenant_id=$2 AND deleted_at IS NULL",
		scope.Table.ID, scope.Sub.TenantID)
	if _, err := db.One("record", []string{}, err); err != nil {
		return nil, err
	}
	defer rows.Close()
	listed, err := db.Collect(rows, func(row pgx.Rows) (recordRow, error) {
		var (
			scan recordRow
			raw  []byte
		)
		if err := row.Scan(&scan.ID, &raw); err != nil {
			return recordRow{}, err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &scan.Data); err != nil {
				return recordRow{}, err
			}
		}
		return scan, nil
	})
	if _, err := db.One("record", listed, err); err != nil {
		return nil, err
	}
	fields := newFieldSet(scope.Fields)
	ids := make([]string, 0, len(listed))
	for _, record := range listed {
		if matchesPredicate(s.registry, fields.byID, record.Data, scope.Desc.RowPredicate) {
			ids = append(ids, record.ID)
		}
	}
	return ids, nil
}

// recordRow is one records row as the row-scope resolver reads it: the id plus
// the stored data the predicate is evaluated against.
type recordRow struct {
	ID   string
	Data map[string]any
}
