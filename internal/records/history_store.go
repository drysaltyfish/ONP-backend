package records

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

// historyColumns is the column list of one history entry, in scan order.
const historyColumns = "seq, record_id, COALESCE(field_id,''), actor_id, kind, before_value, after_value, request_id, created_at"

// historyFilter is the WHERE clause of one history read. Every member is
// optional except the table, so the record, table, time and actor filters all
// share one statement builder instead of four hand-written ones.
type historyFilter struct {
	tableID  string
	recordID string
	actorID  string
	from     time.Time
	to       *time.Time
	// recordIDs narrows the read to the rows inside the caller's read scope.
	// nil means "no row predicate was applied"; an empty slice means the
	// predicate matched nothing and the read returns nothing.
	recordIDs []string
}

// clause renders the parameterized WHERE fragment and its arguments.
func (f historyFilter) clause() (string, []any) {
	args := []any{f.tableID}
	parts := []string{"table_id = $1"}
	placeholder := func() string { return "$" + strconv.Itoa(len(args)) }
	if f.recordID != "" {
		args = append(args, f.recordID)
		parts = append(parts, "record_id = "+placeholder())
	}
	if !f.from.IsZero() {
		args = append(args, f.from)
		parts = append(parts, "created_at >= "+placeholder())
	}
	if f.to != nil {
		args = append(args, *f.to)
		parts = append(parts, "created_at <= "+placeholder())
	}
	if f.actorID != "" {
		args = append(args, f.actorID)
		parts = append(parts, "actor_id = "+placeholder())
	}
	if f.recordIDs != nil {
		args = append(args, f.recordIDs)
		parts = append(parts, "record_id = ANY("+placeholder()+")")
	}
	return strings.Join(parts, " AND "), args
}

// readHistory reads one page of the operation log and counts the matching rows.
// Entries are newest first, ordered by write time and then by sequence, so the
// order is total and a page boundary never repeats or skips an entry.
func readHistory(ctx context.Context, q db.Querier, filter historyFilter, limit, offset int) ([]HistoryEntry, int, error) {
	where, args := filter.clause()
	statement := "SELECT " + historyColumns + " FROM operations WHERE " + where +
		" ORDER BY created_at DESC, seq DESC LIMIT $" + strconv.Itoa(len(args)+1) +
		" OFFSET $" + strconv.Itoa(len(args)+2)
	rows, err := q.Query(ctx, statement, append(args, limit, offset)...)
	if _, err := db.One("operation", []HistoryEntry{}, err); err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	entries, err := db.Collect(rows, scanHistoryEntry)
	if _, err := db.One("operation", entries, err); err != nil {
		return nil, 0, err
	}
	// Close the cursor before the count: when q is the caller's transaction, a
	// second statement on the same connection while the rows are open fails
	// with "conn busy". The deferred close stays for the error paths.
	rows.Close()
	var total int
	countErr := q.QueryRow(ctx, "SELECT count(*) FROM operations WHERE "+where, args...).Scan(&total)
	if _, err := db.One("operation", total, countErr); err != nil {
		return nil, 0, err
	}
	return entries, total, nil
}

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
	// The database hands timestamptz back in the session zone; the wire form is
	// always UTC so a client never has to reason about the server locale.
	entry.At = entry.At.UTC()
	return entry, nil
}
