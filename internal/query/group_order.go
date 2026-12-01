package query

import (
	"strings"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
)

// maxGroupOrder is the number of group dimensions one read may order by. It
// mirrors the aggregate group cap: a view configures at most two, and the read
// and the summary must agree on the key list.
const maxGroupOrder = 2

// withGroupOrder prepends the group dimensions of a grouped view read to the
// compiled sort (spec D2.3). The expression is the whole stored JSON value —
// exactly the expression the aggregate groups and orders its buckets by — so
// the flat page and the group summary walk the keys in the same order, and the
// expression index of ticket 03 (gidx_*) serves both.
//
// The group dimensions are ordered ascending with nulls last, like the sort
// terms; the view sort keys keep their own direction and their relative order
// after them. The record ID stays the last term, so a page boundary is stable.
//
// The dimensions are validated like any other field reference: an unknown field
// is a 422, a field the caller may not read is the same 403 as a sort key, and
// a type that cannot be a group dimension is a 422 naming the group member.
func (c *catalog) withGroupOrder(groupOrder []string, spec sortSpec) (sortSpec, error) {
	if len(groupOrder) == 0 {
		return spec, nil
	}
	if len(groupOrder) > maxGroupOrder {
		return sortSpec{}, errGroupOrderShape("a grouped read orders by at most 2 fields")
	}
	terms := make([]sortTerm, 0, len(groupOrder)+len(spec.terms))
	seen := make(map[string]struct{}, len(groupOrder))
	for _, fieldID := range groupOrder {
		field, err := c.groupOrderField(fieldID)
		if err != nil {
			return sortSpec{}, err
		}
		if _, duplicate := seen[fieldID]; duplicate {
			return sortSpec{}, errGroupOrderShape("the group dimensions repeat field " + fieldID)
		}
		seen[fieldID] = struct{}{}
		terms = append(terms, sortTerm{
			name:      field.ID,
			direction: directionAsc,
			expr:      "(data->" + quoteField(field.ID) + ")",
			kind:      termText,
		})
	}
	terms = append(terms, spec.terms...)
	order := make([]string, 0, len(terms))
	signature := make([]string, 0, len(terms))
	for _, term := range terms {
		order = append(order, term.expr+" "+strings.ToUpper(term.direction)+" NULLS LAST")
		signature = append(signature, term.name+":"+term.direction)
	}
	return sortSpec{terms: terms, order: strings.Join(order, ", "), signature: signature}, nil
}

// groupOrderField resolves one group dimension of a read.
func (c *catalog) groupOrderField(fieldID string) (data.Field, error) {
	if !validFieldID(fieldID) {
		return data.Field{}, errGroupOrderShape("a group dimension must be a field id: " + fieldID)
	}
	field, known := c.byID[fieldID]
	if !known {
		return data.Field{}, errGroupOrderShape("unknown field: " + fieldID)
	}
	if !c.isReadable(fieldID) {
		return data.Field{}, policy.FieldForbidden([]string{fieldID})
	}
	if !GroupableType(field.Type) {
		return data.Field{}, errGroupOrderShape("a " + string(field.Type) + " field cannot be a group dimension")
	}
	return field, nil
}

// errGroupOrderShape is the 422 of a group dimension the read cannot compile.
func errGroupOrderShape(reason string) *errs.Error {
	e := errs.Invalid(reason)
	e.Details = map[string]any{"fields": []map[string]any{errs.FieldError("group", reason)}}
	return e
}
