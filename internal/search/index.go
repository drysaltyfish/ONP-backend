package search

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
)

// IndexedType reports whether a field type is part of the search index. The
// text-like types carry free text a user would search for; a select, a date or
// a relation value is filtered, not searched (spec D7.2).
func IndexedType(t fieldtype.Type) bool {
	switch t {
	case fieldtype.Text, fieldtype.Phone, fieldtype.URL:
		return true
	default:
		return false
	}
}

// Index is the derived record_search index. Every method runs inside the
// caller's transaction: record_search follows records.data one way, and a
// rolled back write must leave no row behind (spec D7.3).
type Index struct {
	tokenizer *Tokenizer
	clock     clock.Clock
}

// NewIndex builds the index writer over one tokenizer.
func NewIndex(tokenizer *Tokenizer, clk clock.Clock) (*Index, error) {
	if tokenizer == nil {
		return nil, fmt.Errorf("search: the tokenizer is required")
	}
	return &Index{tokenizer: tokenizer, clock: clock.Or(clk)}, nil
}

// IndexRecord replaces the search rows of one record. A text-like field with an
// empty token list (or no stored value) loses its row instead of keeping a
// stale one, so clearing a cell stops matching it. fields is the active field
// list of the table; a field type that is not indexed is skipped.
func (i *Index) IndexRecord(ctx context.Context, q db.Querier, tableID, recordID string,
	fields []data.Field, cellData map[string]any, at time.Time) error {
	if i == nil {
		return nil
	}
	if at.IsZero() {
		at = i.clock.Now().UTC()
	}
	for _, field := range fields {
		if !IndexedType(field.Type) {
			continue
		}
		text, _ := cellData[field.ID].(string)
		tokens := strings.Join(i.tokenizer.Tokens(text), " ")
		if tokens == "" {
			if err := i.DropField(ctx, q, tableID, field.ID, recordID); err != nil {
				return err
			}
			continue
		}
		if err := i.upsert(ctx, q, tableID, recordID, field.ID, tokens, at); err != nil {
			return err
		}
	}
	return nil
}

// DropRecord removes every search row of one record. It runs in the same
// transaction as the soft delete, so a deleted record stops matching at once
// even before the physical purge (spec D7.3).
func (i *Index) DropRecord(ctx context.Context, q db.Querier, tableID, recordID string) error {
	if i == nil {
		return nil
	}
	_, err := q.Exec(ctx, "DELETE FROM record_search WHERE table_id=$1 AND record_id=$2", tableID, recordID)
	return err
}

// DropField removes the rows of one field of one record (or of the whole table
// when recordID is empty). It is the cleanup of a cleared cell and of a deleted
// field definition.
func (i *Index) DropField(ctx context.Context, q db.Querier, tableID, fieldID, recordID string) error {
	if i == nil {
		return nil
	}
	if recordID == "" {
		_, err := q.Exec(ctx, "DELETE FROM record_search WHERE table_id=$1 AND field_id=$2", tableID, fieldID)
		return err
	}
	_, err := q.Exec(ctx, "DELETE FROM record_search WHERE table_id=$1 AND record_id=$2 AND field_id=$3",
		tableID, recordID, fieldID)
	return err
}

// IndexField rebuilds the rows of one field across the active records of a
// table. A restored field definition brings back stored values the index lost
// with the definition, so the definition and its index come back in one
// transaction (the data-model field restore hook).
func (i *Index) IndexField(ctx context.Context, q db.Querier, tableID string, field data.Field, at time.Time) error {
	if i == nil || !IndexedType(field.Type) {
		return nil
	}
	if at.IsZero() {
		at = i.clock.Now().UTC()
	}
	rows, err := q.Query(ctx,
		"SELECT id, data->>$2 FROM records WHERE table_id=$1 AND deleted_at IS NULL AND data ? $2",
		tableID, field.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	type hit struct {
		recordID string
		text     string
	}
	hits := make([]hit, 0, 64)
	for rows.Next() {
		var row hit
		if err := rows.Scan(&row.recordID, &row.text); err != nil {
			return err
		}
		hits = append(hits, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, row := range hits {
		tokens := strings.Join(i.tokenizer.Tokens(row.text), " ")
		if tokens == "" {
			if err := i.DropField(ctx, q, tableID, field.ID, row.recordID); err != nil {
				return err
			}
			continue
		}
		if err := i.upsert(ctx, q, tableID, row.recordID, field.ID, tokens, at); err != nil {
			return err
		}
	}
	return nil
}

// upsert writes the token row of one cell.
func (i *Index) upsert(ctx context.Context, q db.Querier, tableID, recordID, fieldID, tokens string, at time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO record_search (table_id, record_id, field_id, tokens, updated_at)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (table_id, record_id, field_id) DO UPDATE
		SET tokens = EXCLUDED.tokens, updated_at = EXCLUDED.updated_at`,
		tableID, recordID, fieldID, tokens, at)
	return err
}
