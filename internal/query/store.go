package query

import (
	"context"
	"fmt"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5"
)

// run executes one compiled plan and projects the rows. It fetches one row more
// than the page size so it can tell whether a next page exists without a second
// count query. capability stamps each row before project trims it: the row
// predicate reads stored values, so it must see the untrimmed data.
func (s *Service) run(ctx context.Context, q db.Querier, built plan, cat *catalog,
	selection, mask map[string]struct{}, capability records.Writability) (Page, error) {
	statement := "SELECT " + records.RecordColumns + " FROM records WHERE " + built.where + " ORDER BY " + built.order
	args := append([]any(nil), built.args...)
	statement += fmt.Sprintf(" LIMIT $%d", len(args)+1)
	args = append(args, built.limit+1)
	if built.offset != nil {
		statement += fmt.Sprintf(" OFFSET $%d", len(args)+1)
		args = append(args, *built.offset)
	}
	rows, err := q.Query(ctx, statement, args...)
	if _, err := db.One("record", []records.Record{}, err); err != nil {
		return Page{}, err
	}
	defer rows.Close()

	fetched, err := db.Collect(rows, func(row pgx.Rows) (records.Record, error) {
		record, err := records.ScanRecord(row)
		if err != nil {
			return records.Record{}, err
		}
		record.CanWrite, record.FieldsWritable = capability.Of(record.Data)
		return project(cat, record, selection, mask), nil
	})
	if _, err := db.One("record", fetched, err); err != nil {
		return Page{}, err
	}
	// Close the cursor before the count query: when q is the caller's
	// transaction (the collaboration snapshot), a second statement on the same
	// connection while the rows are open fails with "conn busy". q may be the
	// pool for a regular page, where the pool would hide the mistake.
	rows.Close()
	hasMore := len(fetched) > built.limit
	items := fetched
	if hasMore {
		items = fetched[:built.limit]
	}
	if items == nil {
		items = []records.Record{}
	}
	page := Page{Items: items}
	if len(items) == 0 {
		page.Items = []records.Record{}
	}
	if !built.cursorMode {
		total, err := s.count(ctx, q, built)
		if err != nil {
			return Page{}, err
		}
		page.Total = &total
	}
	// A grouped page is offset-only: the group dimensions are not part of the
	// cursor tuple, so no cursor is handed over.
	if hasMore && len(items) > 0 && !built.grouped {
		last := items[len(items)-1]
		cursor, err := encodeCursor(s.secret, cursorPayload{
			TableID: last.TableID,
			Sort:    built.spec.signature,
			Keys:    cursorKeys(cat, built.spec, last),
			ID:      last.ID,
		})
		if err != nil {
			return Page{}, err
		}
		page.NextCursor = cursor
	}
	return page, nil
}

// count returns the total number of rows the same filter and predicate match.
func (s *Service) count(ctx context.Context, q db.Querier, built plan) (int, error) {
	var total int
	scanErr := q.QueryRow(ctx, "SELECT count(*) FROM records WHERE "+built.where, built.args...).Scan(&total)
	if _, err := db.One("record", total, scanErr); err != nil {
		return 0, err
	}
	return total, nil
}

// cursorKeys renders the sort tuple of one returned row in the form the keyset
// comparison expects: the canonical text of the stored value, and the record ID
// for the final tiebreak term.
func cursorKeys(cat *catalog, spec sortSpec, record records.Record) []*string {
	keys := make([]*string, 0, len(spec.terms))
	for _, term := range spec.terms {
		switch term.kind {
		case termID:
			value := record.ID
			keys = append(keys, &value)
		case termTimestamp:
			value := record.CreatedAt.UTC().Format(rfc3339Nano)
			keys = append(keys, &value)
		default:
			field, known := cat.byID[term.name]
			if !known {
				keys = append(keys, nil)
				continue
			}
			keys = append(keys, sortValue(field, record.Data[field.ID], term.kind))
		}
	}
	return keys
}

// rfc3339Nano keeps the sub-second part of the creation time: the keyset
// comparison is strict, so a truncated value could repeat or skip a row.
const rfc3339Nano = "2006-01-02T15:04:05.999999Z07:00"

// sortValue renders the stored value of a sortable field as the text the keyset
// comparison uses.
func sortValue(field data.Field, value any, kind termKind) *string {
	if value == nil {
		return nil
	}
	if kind == termNumeric {
		text, ok := numericTextOf(value)
		if !ok {
			return nil
		}
		canonical, ok := fieldtype.CanonicalDecimal(text)
		if !ok {
			return nil
		}
		return &canonical
	}
	if field.Type == fieldtype.User && multipleValue(field) {
		items, ok := value.([]any)
		if !ok || len(items) == 0 {
			return nil
		}
		text, ok := items[0].(string)
		if !ok {
			return nil
		}
		return &text
	}
	text, ok := value.(string)
	if !ok {
		return nil
	}
	// An empty string is a stored value, not a null: the keyset comparison must
	// compare against '' like the ORDER BY does.
	return &text
}

// multipleValue reports whether a person field stores an array.
func multipleValue(field data.Field) bool {
	multiple, _ := field.Property["multiple"].(bool)
	return multiple
}
