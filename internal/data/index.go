package data

import (
	"context"
	"strings"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
)

// indexPrefix prefixes every expression index this package creates. The name
// is derived from the table and field IDs, so a type change replaces the same
// index instead of leaving stale ones behind.
const indexPrefix = "fidx_"

func indexName(tableID, fieldID string) string {
	return indexPrefix + strings.ToLower(tableID) + "_" + strings.ToLower(fieldID)
}

// quoteLiteral quotes a string literal for DDL, where parameters are not
// allowed. IDs are ULIDs, but quoting keeps the statement safe by
// construction.
func quoteLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// ensureFieldIndex drops and recreates the expression indexes of a field
// according to its type. The indexes are an optimization: queries stay correct
// without them, and types with IndexNone get no index at all.
func ensureFieldIndex(ctx context.Context, q db.Querier, field Field) error {
	if err := dropFieldIndex(ctx, q, field.TableID, field.ID); err != nil {
		return err
	}
	if err := ensureGroupIndex(ctx, q, field); err != nil {
		return err
	}
	name := indexName(field.TableID, field.ID)
	quotedName := "\"" + name + "\""
	key := quoteLiteral(field.ID)
	var statement string
	switch fieldtype.Default().IndexKind(field.Type) {
	case fieldtype.IndexBTreeNumber:
		// The query path always scopes a table and skips deleted rows, so the
		// btree index leads with the table and is partial on the active rows: a
		// filtered or ordered scan of one table can then use it directly
		// (ticket 08 reads, ticket 06 owns the index lifecycle).
		statement = "CREATE INDEX " + quotedName + " ON records (table_id, ((data->>" + key + ")::numeric)) WHERE deleted_at IS NULL"
	case fieldtype.IndexBTreeDate, fieldtype.IndexBTreeText:
		statement = "CREATE INDEX " + quotedName + " ON records (table_id, (data->>" + key + ")) WHERE deleted_at IS NULL"
	case fieldtype.IndexGIN:
		statement = "CREATE INDEX " + quotedName + " ON records USING gin ((data->" + key + ") jsonb_path_ops) WHERE deleted_at IS NULL"
	default:
		return nil
	}
	_, err := q.Exec(ctx, statement)
	return err
}

// dropFieldIndex removes both expression indexes of a field if they exist: the
// per-type index of the filter/sort path and the aggregate group index.
func dropFieldIndex(ctx context.Context, q db.Querier, tableID, fieldID string) error {
	if _, err := q.Exec(ctx, "DROP INDEX IF EXISTS \""+indexName(tableID, fieldID)+"\""); err != nil {
		return err
	}
	_, err := q.Exec(ctx, "DROP INDEX IF EXISTS \""+groupIndexName(tableID, fieldID)+"\"")
	return err
}

// groupIndexPrefix prefixes the aggregate group index of a field. Migration 0012
// creates the same index for the fields that existed then; this lifecycle keeps
// the set complete for the fields added, converted or restored afterwards, so a
// grouped view read (ticket 06) and an aggregate group dimension (ticket 03)
// always find the same index.
const groupIndexPrefix = "gidx_"

func groupIndexName(tableID, fieldID string) string {
	return groupIndexPrefix + strings.ToLower(tableID) + "_" + strings.ToLower(fieldID)
}

// groupIndexed reports whether a field type belongs to the group index set. The
// list is migration 0012's, on purpose: text is absent because a text cell may
// hold 100,000 characters, which no btree entry can store, and the multi-value
// types already carry the GIN index their membership filters use.
func groupIndexed(t fieldtype.Type) bool {
	switch t {
	case fieldtype.SingleSelect, fieldtype.Date, fieldtype.Checkbox, fieldtype.User, fieldtype.Link:
		return true
	case fieldtype.Type("duplex_link"):
		// Ticket 02 registers the relation type; naming it here keeps the index
		// set independent of whether the registry of this branch knows it.
		return true
	default:
		return false
	}
}

// ensureGroupIndex creates the aggregate group index of a field when its type is
// in the group index set. The DDL is the migration's: a btree on the whole JSON
// value, led by the table and partial on the active rows, so a grouped scan of
// one table can read the keys in order instead of sorting them.
func ensureGroupIndex(ctx context.Context, q db.Querier, field Field) error {
	if !groupIndexed(field.Type) {
		return nil
	}
	_, err := q.Exec(ctx, "CREATE INDEX IF NOT EXISTS \""+groupIndexName(field.TableID, field.ID)+
		"\" ON records (table_id, (data->"+quoteLiteral(field.ID)+")) WHERE deleted_at IS NULL")
	return err
}

// indexExists reports whether the expression index of a field exists.
func indexExists(ctx context.Context, q db.Querier, tableID, fieldID string) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_indexes WHERE schemaname=current_schema() AND indexname=$1)",
		indexName(tableID, fieldID)).Scan(&exists)
	return exists, err
}
