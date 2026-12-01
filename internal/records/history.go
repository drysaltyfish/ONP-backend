package records

import (
	"context"
	"sort"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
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

// RecordHistory is the record-level history response. It is an items-only page
// (x-pagination: none) plus the fields the caller may not read: those entries
// are omitted entirely, so their old and new values never leave the server.
type RecordHistory struct {
	pagination.Page[HistoryEntry]
	FieldsOmitted []string `json:"fields_omitted,omitempty"`
}

// RecordHistory reads the field-level history of one record. The caller must be
// able to read the record: a record outside the read scope is a 404, exactly
// like the record read path, so history never becomes an existence oracle.
func (s *Service) RecordHistory(ctx context.Context, recordID string, limit int) (RecordHistory, error) {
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
		return RecordHistory{}, errNotFound("record")
	}
	entries, err := historyForRecord(ctx, s.pool, tableID, recordID, limit)
	if err != nil {
		return RecordHistory{}, err
	}
	kept, omitted := trimHistory(scope, entries)
	return RecordHistory{Page: pagination.NewItemsPage(kept), FieldsOmitted: omitted}, nil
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

// historyForRecord reads the newest operations of one record.
func historyForRecord(ctx context.Context, q db.Querier, tableID, recordID string, limit int) ([]HistoryEntry, error) {
	rows, err := q.Query(ctx, "SELECT "+historyColumns+" FROM operations WHERE table_id=$1 AND record_id=$2 "+
		"ORDER BY created_at DESC, seq DESC LIMIT $3", tableID, recordID, limit)
	if _, err := db.One("operation", []HistoryEntry{}, err); err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := db.Collect(rows, scanHistoryEntry)
	if _, err := db.One("operation", out, err); err != nil {
		return nil, err
	}
	return out, nil
}

// historyColumns is the column list of one history entry, in scan order.
const historyColumns = "seq, record_id, COALESCE(field_id,''), actor_id, kind, before_value, after_value, request_id, created_at"

// scanHistoryEntry decodes one operations row into a history entry.
func scanHistoryEntry(row pgx.Rows) (HistoryEntry, error) {
	var (
		entry         HistoryEntry
		before, after []byte
	)
	if err := row.Scan(&entry.Seq, &entry.RecordID, &entry.FieldID, &entry.ActorID, &entry.Kind,
		&before, &after, &entry.RequestID, &entry.At); err != nil {
		return HistoryEntry{}, err
	}
	entry.Before = decodeJSON(before)
	entry.After = decodeJSON(after)
	return entry, nil
}
