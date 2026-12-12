package records

import (
	"sort"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/policy"
)

// Writability is the answer to "may this caller update this row, and which
// fields may it write" for one resolved authorization view (ADR-0017).
//
// It is built once per read scope or write session, because the field set and
// the row predicate are scope facts; the row-level answer is computed per row,
// because a row predicate reads the row data. There is deliberately no cache:
// a row-level answer depends on the values the row holds now, so caching it per
// (table, subject) would serve an answer that the next write invalidates.
type Writability struct {
	registry *fieldtype.Registry
	byID     map[string]data.Field
	desc     policy.Description
	// fields is the sorted writable field list; it is the same set the write
	// path accepts, so it already excludes the server-assigned fields.
	fields []string
	// update reports whether the caller holds record:update. The writable field
	// set alone cannot answer that: it is derived from record:create as well.
	update bool
}

// NewWritability resolves the capability evaluator of one authorization view.
// fields is the active field list of the table, the same list the description
// was computed with.
func NewWritability(registry *fieldtype.Registry, fields []data.Field, desc policy.Description) Writability {
	byID := make(map[string]data.Field, len(fields))
	for _, field := range fields {
		byID[field.ID] = field
	}
	writable := make([]string, 0, len(desc.WritableFields))
	for _, fieldID := range desc.WritableFields {
		field, known := byID[fieldID]
		if !known {
			continue
		}
		// The write path refuses a server-maintained cell with 422
		// field.readonly before it consults the writable set (validate.go), so
		// the published set has to apply the same rule or it would advertise a
		// cell whose write is rejected for another reason.
		if field.System || (registry != nil && registry.IsServerAssigned(field.Type)) {
			continue
		}
		writable = append(writable, fieldID)
	}
	sort.Strings(writable)
	return Writability{
		registry: registry, byID: byID, desc: desc, fields: writable,
		update: desc.Can(policy.ResourceRecord, policy.ActionUpdate),
	}
}

// Of answers the capability of one row from its current values. The row
// predicate is evaluated by the same in-process interpreter the write path
// uses, so the answer is the write decision for an update that leaves the
// predicate fields alone.
func (w Writability) Of(cellData map[string]any) (bool, []string) {
	if !w.update {
		return false, w.fields
	}
	return matchesPredicate(w.registry, w.byID, cellData, RowPredicate(w.desc.RowPredicate)), w.fields
}
