package query

import (
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// ValidateFilter compiles a stored filter against the active fields of a table
// without touching the database. It is the validation entry ticket 09 reuses
// when a view configuration is saved: the shape, the depth, the node budget,
// the operator whitelist and the value types are exactly the ones the read
// path applies. An unknown field reports the same 403 the read path answers,
// so a caller that persists configuration decides how to translate a field
// that is not an active field of the table.
func ValidateFilter(fields []data.Field, registry *fieldtype.Registry, filter map[string]any) error {
	cat := newCatalog(fields, registry)
	_, err := cat.compileFilter(filter, compileOptions{enforceReadable: true})
	return err
}

// ValidateSort compiles stored sort keys against the active fields of a table
// without touching the database. It enforces the three-key cap and the type
// whitelist of the read path.
func ValidateSort(fields []data.Field, registry *fieldtype.Registry, keys []SortKey) error {
	cat := newCatalog(fields, registry)
	_, err := cat.compileSort(keys)
	return err
}
