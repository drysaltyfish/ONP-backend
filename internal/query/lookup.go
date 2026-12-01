package query

import (
	"context"
	"net/http"
	"sort"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/records"
)

// The lookup property members. They are the contract internal/link declares
// for the type; the read path reads them the way it already reads the other
// property members (format, multiple), so the query slice does not depend on
// the link slice.
const (
	lookupLinkFieldProperty   = "link_field_id"
	lookupTargetFieldProperty = "target_field_id"
	relationTargetProperty    = "target_table_id"
)

// lookupTarget is the resolved metadata one lookup field needs to compile a
// filter: the relation field it resolves through, the target field definition
// and the caller visibility of both.
type lookupTarget struct {
	// tenantID is the tenant the relation edges live in.
	tenantID string
	// linkFieldID is the relation field the lookup resolves through.
	linkFieldID string
	// field is the target field definition.
	field data.Field
	// readable reports whether the caller may observe the target table and the
	// target field. false compiles every comparison to "no value".
	readable bool
	// predicate is the compiled row predicate of the target table.
	predicate clause
}

// lookupSource returns the relation field and the target field of a lookup
// definition.
func lookupSource(field data.Field) (linkFieldID, targetFieldID string, ok bool) {
	if field.Type != fieldtype.Lookup {
		return "", "", false
	}
	linkFieldID, _ = field.Property[lookupLinkFieldProperty].(string)
	targetFieldID, _ = field.Property[lookupTargetFieldProperty].(string)
	if !validFieldID(linkFieldID) || !validFieldID(targetFieldID) {
		return "", "", false
	}
	return linkFieldID, targetFieldID, true
}

// relationTarget returns the target table of a relation field definition.
func relationTarget(field data.Field) (string, bool) {
	if field.Type != fieldtype.Link && field.Type != fieldtype.DuplexLink {
		return "", false
	}
	target, ok := field.Property[relationTargetProperty].(string)
	if !ok || !validFieldID(target) {
		return "", false
	}
	return target, true
}

// resolveLookups loads the metadata the lookup filter compiler needs. Only the
// lookup fields the filter or the row predicate references are resolved, so a
// table with lookups pays nothing for a request that does not filter on one.
func (s *Service) resolveLookups(ctx context.Context, cat *catalog, nodes ...map[string]any) error {
	referenced := map[string]struct{}{}
	for _, node := range nodes {
		collectFieldIDs(node, referenced)
	}
	ids := make([]string, 0, len(referenced))
	for fieldID := range referenced {
		if field, known := cat.byID[fieldID]; known && field.Type == fieldtype.Lookup {
			ids = append(ids, fieldID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	for _, fieldID := range ids {
		target, err := s.resolveLookupTarget(ctx, cat, cat.byID[fieldID])
		if err != nil {
			return err
		}
		if cat.lookups == nil {
			cat.lookups = make(map[string]lookupTarget, len(ids))
		}
		cat.lookups[fieldID] = target
	}
	return nil
}

// resolveLookupTarget resolves one lookup field. A target the caller cannot
// observe yields a target with readable=false instead of an error: the value is
// null for every row, and neither the target table nor the target field is
// probed.
func (s *Service) resolveLookupTarget(ctx context.Context, cat *catalog, field data.Field) (lookupTarget, error) {
	unreadable := lookupTarget{tenantID: cat.tenantID}
	linkFieldID, targetFieldID, ok := lookupSource(field)
	if !ok {
		return unreadable, nil
	}
	unreadable.linkFieldID = linkFieldID
	relation, known := cat.byID[linkFieldID]
	if !known {
		return unreadable, nil
	}
	targetTable, ok := relationTarget(relation)
	if !ok {
		return unreadable, nil
	}
	scope, err := s.records.ReadScope(ctx, targetTable)
	if err != nil {
		if typed, ok := errs.As(err); ok && (typed.Status == http.StatusForbidden || typed.Status == http.StatusNotFound) {
			return unreadable, nil
		}
		return lookupTarget{}, err
	}
	target, found := fieldOf(scope.Fields, targetFieldID)
	if !found || !readableIn(scope.Desc.ReadableFields, targetFieldID) {
		return unreadable, nil
	}
	predicate, err := s.predicateClause(scope)
	if err != nil {
		// A target row predicate this compiler cannot evaluate means "no target
		// row is visible", exactly like the record list treats its own predicate.
		return unreadable, nil
	}
	return lookupTarget{
		tenantID:    cat.tenantID,
		linkFieldID: linkFieldID,
		field:       target,
		readable:    true,
		predicate:   predicate,
	}, nil
}

// predicateClause compiles the row predicate of one resolved read scope.
func (s *Service) predicateClause(scope records.ReadScope) (clause, error) {
	cat := newCatalog(scope.Fields)
	cat.registry = s.registry
	return cat.compileFilter(scope.Desc.RowPredicate, compileOptions{})
}

// collectFieldIDs gathers every field reference of a filter AST.
func collectFieldIDs(node any, out map[string]struct{}) {
	switch value := node.(type) {
	case map[string]any:
		for key, child := range value {
			if key == "field" {
				if fieldID, ok := child.(string); ok {
					out[fieldID] = struct{}{}
				}
			}
			collectFieldIDs(child, out)
		}
	case []any:
		for _, child := range value {
			collectFieldIDs(child, out)
		}
	}
}

// fieldOf finds one field of a table by id.
func fieldOf(fields []data.Field, fieldID string) (data.Field, bool) {
	for _, field := range fields {
		if field.ID == fieldID {
			return field, true
		}
	}
	return data.Field{}, false
}

// readableIn reports whether one field id is in the readable set.
func readableIn(readable []string, fieldID string) bool {
	for _, candidate := range readable {
		if candidate == fieldID {
			return true
		}
	}
	return false
}

// lookupLeaf compiles a filter on a lookup field. The value of a lookup cell is
// the target field value of the records the relation cell points at, so the
// filter is an EXISTS over the relation edges joined to the target rows. The
// target row predicate is ANDed inside the subquery, which is what makes an
// invisible target row contribute no value.
func (cp *compiler) lookupLeaf(field data.Field, node map[string]any) (string, error) {
	op, _ := node["op"].(string)
	if op == "" {
		return "", errFilterShape("op is required on a filter leaf")
	}
	value, hasValue := node["value"]
	if hasValue && value == nil {
		hasValue = false
	}
	if !hasValue && op != fieldtype.OpIsEmpty && op != fieldtype.OpIsNotEmpty {
		return "", errFilterValue(field.ID, "value is required for operator "+op)
	}
	if hasValue && (op == fieldtype.OpIsEmpty || op == fieldtype.OpIsNotEmpty) {
		return "", errFilterValue(field.ID, op+" takes no value")
	}
	target, resolved := cp.cat.lookups[field.ID]
	if !resolved || !target.readable {
		// The target cannot be observed, so every value is null: an empty test
		// matches every row and a comparison matches none. Nothing about the
		// target is probed, and the operator is not narrowed because the target
		// field type is not observable either.
		if op == fieldtype.OpIsEmpty {
			return "(TRUE)", nil
		}
		return "(FALSE)", nil
	}
	if !operatorAllowed(cp.cat.registry, target.field, op) {
		return "", errOperatorNotSupported(field.ID, op)
	}
	// "has a value" is the target field not being empty; the is_empty and
	// is_not_empty tests are the negation of it, so a target whose field is
	// null does not count as a value.
	hasValueSQL, err := cp.buildLeaf(target.field, fieldtype.OpIsNotEmpty, nil)
	if err != nil {
		return "", err
	}
	switch op {
	case fieldtype.OpIsEmpty:
		return "(NOT " + cp.lookupExists(target, hasValueSQL) + ")", nil
	case fieldtype.OpIsNotEmpty:
		return cp.lookupExists(target, hasValueSQL), nil
	}
	inner, err := cp.buildLeaf(target.field, op, value)
	if err != nil {
		return "", err
	}
	return cp.lookupExists(target, inner), nil
}

// lookupExists renders the correlated EXISTS of one lookup comparison. The
// edges are the single source of truth of the relation (ticket 02), read on the
// (table_id, record_id, field_id) index; the target rows are the live records of
// the target table. Every value is a parameter; the only literals are the quoted
// field ids of the target field, which come from the stored definitions.
func (cp *compiler) lookupExists(target lookupTarget, inner string) string {
	table := cp.arg(cp.cat.tableID)
	tenant := cp.arg(target.tenantID)
	field := cp.arg(target.linkFieldID)
	fragment := "EXISTS (SELECT 1 FROM record_links lk JOIN records t" +
		" ON t.id = lk.target_record_id AND t.table_id = lk.target_table_id" +
		" AND t.tenant_id = lk.tenant_id" +
		" WHERE lk.table_id = " + table + " AND lk.tenant_id = " + tenant +
		" AND lk.field_id = " + field +
		" AND lk.record_id = records.id AND lk.deleted_at IS NULL" +
		" AND t.deleted_at IS NULL"
	if target.predicate.sql != "" {
		base := len(cp.args)
		cp.args = append(cp.args, target.predicate.args...)
		fragment += " AND (" + rebase(target.predicate.sql, base) + ")"
	}
	return fragment + " AND " + inner + ")"
}
