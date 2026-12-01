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
// according to its type. The strategy is read from the registry the service
// was built with, never from a process-wide one: a definition validated
// against one registry must not be indexed by another. The indexes are an
// optimization: queries stay correct without them, and types that declare
// IndexNone get no index at all.
func (s *Service) ensureFieldIndex(ctx context.Context, q db.Querier, field Field) error {
	if err := dropFieldIndex(ctx, q, field.TableID, field.ID); err != nil {
		return err
	}
	spec := s.registry.IndexSpec(field.Type)
	if err := ensureGroupIndex(ctx, q, field, spec); err != nil {
		return err
	}
	statement, indexed := fieldIndexDDL(field, spec)
	if !indexed {
		return nil
	}
	_, err := q.Exec(ctx, statement)
	return err
}

// fieldIndexDDL renders the filter/sort index of one field from its declared
// strategy. The table and column layout is the data layer's; the decision
// whether and how to index is the field type declaration's.
func fieldIndexDDL(field Field, spec fieldtype.IndexSpec) (string, bool) {
	name := "\"" + indexName(field.TableID, field.ID) + "\""
	key := quoteLiteral(field.ID)
	switch spec.Kind {
	case fieldtype.IndexBTreeNumber:
		// The query path always scopes a table and skips deleted rows, so the
		// btree index leads with the table and is partial on the active rows: a
		// filtered or ordered scan of one table can then use it directly
		// (ticket 08 reads, ticket 06 owns the index lifecycle).
		return "CREATE INDEX " + name + " ON records (table_id, ((data->>" + key + ")::numeric)) WHERE deleted_at IS NULL", true
	case fieldtype.IndexBTreeDate, fieldtype.IndexBTreeText:
		return "CREATE INDEX " + name + " ON records (table_id, (data->>" + key + ")) WHERE deleted_at IS NULL", true
	case fieldtype.IndexGIN:
		return "CREATE INDEX " + name + " ON records USING gin ((data->" + key + ") jsonb_path_ops) WHERE deleted_at IS NULL", true
	default:
		return "", false
	}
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

// ensureGroupIndex creates the aggregate group index of a field when its type
// declares one. The set is migration 0012's: text declares no group index
// because a text cell may hold 100,000 characters, which no btree entry can
// store, and the multi-value types already carry the GIN index their membership
// filters use. The DDL is the migration's: a btree on the whole JSON value, led
// by the table and partial on the active rows, so a grouped scan of one table
// can read the keys in order instead of sorting them.
func ensureGroupIndex(ctx context.Context, q db.Querier, field Field, spec fieldtype.IndexSpec) error {
	if !spec.Grouped {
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
