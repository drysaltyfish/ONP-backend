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

// ensureFieldIndex drops and recreates the expression index of a field
// according to its type. The index is an optimization: queries stay correct
// without it, and types with IndexNone get no index at all.
func ensureFieldIndex(ctx context.Context, q db.Querier, field Field) error {
	if err := dropFieldIndex(ctx, q, field.TableID, field.ID); err != nil {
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

// dropFieldIndex removes the expression index of a field if it exists.
func dropFieldIndex(ctx context.Context, q db.Querier, tableID, fieldID string) error {
	_, err := q.Exec(ctx, "DROP INDEX IF EXISTS \""+indexName(tableID, fieldID)+"\"")
	return err
}

// indexExists reports whether the expression index of a field exists.
func indexExists(ctx context.Context, q db.Querier, tableID, fieldID string) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_indexes WHERE schemaname=current_schema() AND indexname=$1)",
		indexName(tableID, fieldID)).Scan(&exists)
	return exists, err
}
