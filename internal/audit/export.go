package audit

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
)

type exportActor struct {
	UserID    string
	TenantID  string
	RequestID string
}

type exportFile struct {
	file *os.File
	Rows int
	Size int64
}

func (f *exportFile) Reader() io.Reader {
	_, _ = f.file.Seek(0, io.SeekStart)
	return f.file
}

func (f *exportFile) Close() {
	name := f.file.Name()
	_ = f.file.Close()
	_ = os.Remove(name)
}

// writeExportRow appends one CSV record and flushes it. A failure here is the
// temporary export file, not caller data, so it is an internal error.
func writeExportRow(writer *csv.Writer, record []string) error {
	if err := writer.Write(record); err != nil {
		return errs.Internal(err)
	}
	writer.Flush()
	return flushExport(writer)
}

// flushExport surfaces a buffered write failure that csv.Writer reports only
// after Flush.
func flushExport(writer *csv.Writer) error {
	if err := writer.Error(); err != nil {
		return errs.Internal(err)
	}
	return nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// prepareAuditExport writes the CSV to a temporary file so that a limit
// breach can still answer 422 instead of truncating an already started
// response. The export itself is audited before any byte is returned.
func (s *Service) prepareAuditExport(ctx context.Context, filter Filter, actor exportActor) (*exportFile, error) {
	tmp, err := os.CreateTemp("", "onp-audit-export-*.csv")
	if err != nil {
		return nil, errs.Internal(fmt.Errorf("create export file: %w", err))
	}
	out := &exportFile{file: tmp}
	cleanup := func() { out.Close() }

	counter := &countingWriter{w: tmp}
	writer := csv.NewWriter(counter)
	header := []string{"id", "tenant_id", "actor_id", "action", "resource_type",
		"resource_id", "before", "after", "request_id", "at"}
	if err := writeExportRow(writer, header); err != nil {
		cleanup()
		return nil, err
	}

	where, args := auditWhere(filter, nil)
	query := `SELECT id, COALESCE(tenant_id, ''), COALESCE(actor_id, ''), action, resource_type,
		resource_id, before_summary, after_summary, request_id, created_at
		FROM audit_logs ` + where + ` ORDER BY created_at DESC, id DESC`
	rows, err := s.pool.Query(ctx, query, args...)
	if _, mapped := db.One("audit log", Entry{}, err); mapped != nil {
		cleanup()
		return nil, mapped
	}
	defer rows.Close()

	rowsWritten := 0
	for rows.Next() {
		var entry Entry
		scanErr := rows.Scan(&entry.ID, &entry.TenantID, &entry.ActorID, &entry.Action,
			&entry.ResourceType, &entry.ResourceID, &entry.Before, &entry.After,
			&entry.RequestID, &entry.At)
		if _, err := db.One("audit log", entry, scanErr); err != nil {
			cleanup()
			return nil, err
		}
		rowsWritten++
		if rowsWritten > s.exportMaxRows {
			cleanup()
			return nil, s.exportTooLarge("rows")
		}
		record := []string{
			entry.ID, entry.TenantID, entry.ActorID, entry.Action, entry.ResourceType,
			entry.ResourceID, string(entry.Before), string(entry.After), entry.RequestID,
			entry.At.UTC().Format(time.RFC3339Nano),
		}
		for i := range record {
			record[i] = guardFormula(record[i])
		}
		if err := writeExportRow(writer, record); err != nil {
			cleanup()
			return nil, err
		}
		if counter.n > s.exportMaxBytes {
			cleanup()
			return nil, s.exportTooLarge("bytes")
		}
	}
	if _, err := db.One("audit log", Entry{}, rows.Err()); err != nil {
		cleanup()
		return nil, err
	}
	if err := flushExport(writer); err != nil {
		cleanup()
		return nil, err
	}

	out.Rows = rowsWritten
	out.Size = counter.n
	if err := s.recordExport(ctx, filter, actor, rowsWritten, counter.n); err != nil {
		cleanup()
		return nil, err
	}
	return out, nil
}

func (s *Service) exportTooLarge(reason string) error {
	err := errs.New("limit.export_too_large", http.StatusUnprocessableEntity,
		"export exceeds the synchronous limit; narrow the filter or time range")
	return errs.WithDetails(err, map[string]any{
		"max_rows": s.exportMaxRows, "max_bytes": s.exportMaxBytes, "exceeded": reason,
	})
}

func (s *Service) recordExport(ctx context.Context, filter Filter, actor exportActor, rows int, size int64) error {
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		event := ports.AuditEvent{
			TenantID: actor.TenantID, ActorID: actor.UserID,
			Action: "audit.export", ResourceType: "audit",
			RequestID: actor.RequestID,
			After:     map[string]any{"filters": filterSummary(filter), "rows": rows, "bytes": size},
		}
		return s.Record(ctx, tx, event)
	})
	if _, err := db.One("audit log", Entry{}, txErr); err != nil {
		return err
	}
	return nil
}

func filterSummary(f Filter) map[string]any {
	out := map[string]any{}
	if f.TenantID != "" {
		out["tenant_id"] = f.TenantID
	}
	if f.ActorID != "" {
		out["actor_id"] = f.ActorID
	}
	if f.ResourceType != "" {
		out["resource_type"] = f.ResourceType
	}
	if f.Action != "" {
		out["action"] = f.Action
	}
	if !f.From.IsZero() {
		out["from"] = f.From.UTC().Format(time.RFC3339Nano)
	}
	if !f.To.IsZero() {
		out["to"] = f.To.UTC().Format(time.RFC3339Nano)
	}
	return out
}

// guardFormula prefixes spreadsheet formula starters so exported cells stay
// inert when opened in a spreadsheet application.
func guardFormula(value string) string {
	if value == "" {
		return value
	}
	switch value[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + value
	}
	return value
}
