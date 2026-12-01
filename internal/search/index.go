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
	"github.com/jackc/pgx/v5"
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

// indexFieldBatch is how many records one page of a field rebuild holds. The
// hook runs inside the caller's schema transaction, so the page bounds the memory
// to one batch instead of one table while the transaction keeps the definition
// and its index in one unit (spec D10).
const indexFieldBatch = 500

// IndexField rebuilds the rows of one field across the active records of a
// table. A restored field definition brings back stored values the index lost
// with the definition, so the definition and its index come back in one
// transaction (the data-model field restore hook).
//
// The records are read page by page, keyed by id, and every page is indexed
// before the next one is read: a table of any size costs one batch of memory,
// not the whole column.
func (i *Index) IndexField(ctx context.Context, q db.Querier, tableID string, field data.Field, at time.Time) error {
	if i == nil || !IndexedType(field.Type) {
		return nil
	}
	if at.IsZero() {
		at = i.clock.Now().UTC()
	}
	type hit struct {
		recordID string
		text     string
	}
	after := ""
	for {
		rows, err := q.Query(ctx, `SELECT id, data->>$3 FROM records
			WHERE table_id = $1 AND deleted_at IS NULL AND data ? $3 AND id > $2
			ORDER BY id LIMIT $4`, tableID, after, field.ID, indexFieldBatch)
		if err != nil {
			return err
		}
		hits, err := db.Collect(rows, func(row pgx.Rows) (hit, error) {
			var out hit
			if err := row.Scan(&out.recordID, &out.text); err != nil {
				return hit{}, err
			}
			return out, nil
		})
		rows.Close()
		if err != nil {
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
		if len(hits) < indexFieldBatch {
			return nil
		}
		after = hits[len(hits)-1].recordID
	}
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
